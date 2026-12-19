package docker

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	pTls "go.keploy.io/server/v3/pkg/agent/proxy/tls"
	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// ComposeSkipTLSTrustEnv, when non-nil and returning true for the target app
// service, tells ModifyComposeForAgent to skip injecting MITM trust-store
// environment variables (JAVA_TOOL_OPTIONS trustStore, SSL_CERT_FILE,
// REQUESTS_CA_BUNDLE, CARGO_HTTP_CAINFO, NODE_EXTRA_CA_CERTS) because the run
// performs no TLS MITM (for example, proxyless / passive TLS capture). The
// shared keploy-tls volume remains mounted for non-MITM assets.
var ComposeSkipTLSTrustEnv func(serviceName string) bool

const (
	keployAppTLSMountPath   = "/tmp/keploy-app-tls"
	maxAppTrustFileBytes    = 16 << 20 // 16 MiB bound per extracted trust file
	maxAppTrustSymlinkDepth = 8
	appTrustExtractTimeout  = 15 * time.Second
)

// shouldSkipTLSTrustEnv reports whether MITM CA/trustStore env vars should be
// omitted for the target app service in this run.
func shouldSkipTLSTrustEnv(opts models.SetupOptions, hookName string) bool {
	if opts.SkipTLSTrustEnv || opts.GlobalPassthrough {
		return true
	}
	if ComposeSkipTLSTrustEnv != nil && ComposeSkipTLSTrustEnv(hookName) {
		return true
	}
	return false
}

// appTrustBundles holds deduplicated PEM bundles extracted from an application
// container's existing trust stores before Keploy rewrites its TLS env vars.
type appTrustBundles struct {
	pemBundle       []byte // app PEM roots (SSL_CERT_FILE/REQUESTS_CA_BUNDLE/OS/certifi)
	javaBundle      []byte // app Java roots (-Djavax.net.ssl.trustStore or JDK cacerts)
	nodeExtraBundle []byte // app NODE_EXTRA_CA_CERTS, if set
}

func (b *appTrustBundles) empty() bool {
	return b == nil || (len(b.pemBundle) == 0 && len(b.javaBundle) == 0 && len(b.nodeExtraBundle) == 0)
}

// bindMount maps a container path prefix to a host path from compose volumes.
type bindMount struct {
	hostPath      string
	containerPath string
}

// appFileReader abstracts reading files/directories from an app container's
// mount + image filesystem so both live Docker extraction and hermetic unit
// tests exercise the exact same trust resolution logic.
type appFileReader interface {
	ReadFile(containerPath string) ([]byte, bool)
	ReadDirFiles(containerDir string) ([][]byte, bool)
}

// bindMountReader resolves container paths against host bind mounts first,
// then falls back to an optional backing reader (such as Docker CopyFromContainer).
type bindMountReader struct {
	mounts  []bindMount
	backing appFileReader
}

func (r *bindMountReader) resolveHost(containerPath string) (string, bool) {
	clean := path.Clean(containerPath)
	if !strings.HasPrefix(clean, "/") {
		return "", false
	}
	// Prefer the longest matching mount target prefix.
	bestLen := -1
	var best bindMount
	for _, m := range r.mounts {
		t := path.Clean(m.containerPath)
		if clean == t || strings.HasPrefix(clean, strings.TrimSuffix(t, "/")+"/") {
			if len(t) > bestLen {
				bestLen = len(t)
				best = m
			}
		}
	}
	if bestLen < 0 {
		return "", false
	}
	rel := strings.TrimPrefix(clean, strings.TrimSuffix(path.Clean(best.containerPath), "/"))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return best.hostPath, true
	}
	return filepath.Join(best.hostPath, filepath.FromSlash(rel)), true
}

func (r *bindMountReader) ReadFile(containerPath string) ([]byte, bool) {
	if hostPath, ok := r.resolveHost(containerPath); ok {
		if data, err := readBoundedHostFile(hostPath, maxAppTrustFileBytes); err == nil && len(data) > 0 {
			return data, true
		}
	}
	if r.backing != nil {
		return r.backing.ReadFile(containerPath)
	}
	return nil, false
}

func (r *bindMountReader) ReadDirFiles(containerDir string) ([][]byte, bool) {
	if hostPath, ok := r.resolveHost(containerDir); ok {
		entries, err := os.ReadDir(hostPath)
		if err == nil {
			var out [][]byte
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				if data, err := readBoundedHostFile(filepath.Join(hostPath, e.Name()), maxAppTrustFileBytes); err == nil && len(data) > 0 {
					out = append(out, data)
					if len(out) >= 256 {
						break
					}
				}
			}
			if len(out) > 0 {
				return out, true
			}
		}
	}
	if r.backing != nil {
		return r.backing.ReadDirFiles(containerDir)
	}
	return nil, false
}

func readBoundedHostFile(p string, limit int64) ([]byte, error) {
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	if info.Size() > limit {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, os.ErrInvalid
	}
	return data, nil
}

// dockerImageReader reads files from an unstarted ephemeral container created
// from a local Docker image via CopyFromContainer, safely following symlinks.
type dockerImageReader struct {
	ctx         context.Context
	idc         *Impl
	containerID string
}

func (r *dockerImageReader) ReadFile(containerPath string) ([]byte, bool) {
	cur := path.Clean(containerPath)
	for depth := 0; depth < maxAppTrustSymlinkDepth; depth++ {
		if !strings.HasPrefix(cur, "/") {
			return nil, false
		}
		rc, _, err := r.idc.CopyFromContainer(r.ctx, r.containerID, cur)
		if err != nil {
			return nil, false
		}
		data, linkTarget, ok := readSingleTarEntry(rc)
		_ = rc.Close()
		if ok {
			return data, true
		}
		if linkTarget == "" {
			return nil, false
		}
		if strings.HasPrefix(linkTarget, "/") {
			cur = path.Clean(linkTarget)
		} else {
			cur = path.Clean(path.Join(path.Dir(cur), linkTarget))
		}
	}
	return nil, false
}

func (r *dockerImageReader) ReadDirFiles(containerDir string) ([][]byte, bool) {
	cur := path.Clean(containerDir)
	for depth := 0; depth < maxAppTrustSymlinkDepth; depth++ {
		if !strings.HasPrefix(cur, "/") {
			return nil, false
		}
		rc, _, err := r.idc.CopyFromContainer(r.ctx, r.containerID, cur)
		if err != nil {
			return nil, false
		}
		tr := tar.NewReader(rc)
		var out [][]byte
		var dirLinkTarget string
		entryCount := 0
		base := path.Base(cur)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				break
			}
			entryCount++
			switch hdr.Typeflag {
			case tar.TypeReg:
				data, err := io.ReadAll(io.LimitReader(tr, maxAppTrustFileBytes+1))
				if err == nil && len(data) > 0 && int64(len(data)) <= maxAppTrustFileBytes {
					out = append(out, data)
				}
			case tar.TypeSymlink:
				cleanName := strings.TrimSuffix(path.Clean(hdr.Name), "/")
				if entryCount == 1 && (cleanName == base || cleanName == ".") {
					// The requested directory itself is a symlink (e.g. RHEL
					// /etc/ssl/certs -> ../pki/tls/certs); resolve and retry.
					dirLinkTarget = hdr.Linkname
					break
				}
				target := hdr.Linkname
				if !strings.HasPrefix(target, "/") {
					entryDir := path.Dir(path.Join(cur, strings.TrimPrefix(hdr.Name, base+"/")))
					target = path.Clean(path.Join(entryDir, target))
				}
				if data, ok := r.ReadFile(target); ok && len(data) > 0 {
					out = append(out, data)
				}
			}
			if dirLinkTarget != "" || len(out) >= 256 {
				break
			}
		}
		_ = rc.Close()
		if dirLinkTarget != "" {
			if strings.HasPrefix(dirLinkTarget, "/") {
				cur = path.Clean(dirLinkTarget)
			} else {
				cur = path.Clean(path.Join(path.Dir(cur), dirLinkTarget))
			}
			continue
		}
		return out, len(out) > 0
	}
	return nil, false
}

func readSingleTarEntry(r io.Reader) (data []byte, linkTarget string, ok bool) {
	tr := tar.NewReader(r)
	hdr, err := tr.Next()
	if err != nil {
		return nil, "", false
	}
	switch hdr.Typeflag {
	case tar.TypeSymlink:
		return nil, hdr.Linkname, false
	case tar.TypeReg:
		b, err := io.ReadAll(io.LimitReader(tr, maxAppTrustFileBytes+1))
		if err != nil || len(b) == 0 || int64(len(b)) > maxAppTrustFileBytes {
			return nil, "", false
		}
		return b, "", true
	default:
		return nil, "", false
	}
}

// extractAppTrustFromReader inspects the resolved app environment and reads
// the app's existing PEM, Java, and Node trust stores.
func extractAppTrustFromReader(env map[string]string, reader appFileReader) *appTrustBundles {
	if reader == nil {
		return nil
	}
	out := &appTrustBundles{}

	// 1. App PEM trust roots: explicit env vars take priority alongside the
	//    app container's OS bundle and Python certifi bundle so Python
	//    requests, OpenSSL, Go, and Rust keep every CA the app trusted.
	var pemParts [][]byte
	for _, key := range []string{"REQUESTS_CA_BUNDLE", "SSL_CERT_FILE", "CARGO_HTTP_CAINFO"} {
		if p := strings.TrimSpace(env[key]); p != "" && !strings.HasPrefix(p, KeployTLSMountPath) {
			if data, ok := reader.ReadFile(p); ok {
				pemParts = append(pemParts, data)
			}
		}
	}
	if certDir := strings.TrimSpace(env["SSL_CERT_DIR"]); certDir != "" {
		for _, d := range strings.Split(certDir, ":") {
			d = strings.TrimSpace(d)
			if d == "" || strings.HasPrefix(d, KeployTLSMountPath) {
				continue
			}
			if files, ok := reader.ReadDirFiles(d); ok {
				pemParts = append(pemParts, files...)
			}
		}
	}
	// Standard Linux OS CA bundle paths inside the app image.
	for _, osPath := range []string{
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
		"/etc/ssl/cert.pem",
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	} {
		if data, ok := reader.ReadFile(osPath); ok {
			pemParts = append(pemParts, data)
			break
		}
	}
	// Python certifi bundle inside the app image (requests uses certifi by
	// default when REQUESTS_CA_BUNDLE/CURL_CA_BUNDLE are unset).
	for _, certifiPath := range candidateCertifiPaths(env) {
		if data, ok := reader.ReadFile(certifiPath); ok {
			pemParts = append(pemParts, data)
			break
		}
	}
	out.pemBundle = pTls.DeduplicatePEMBundles(pemParts...)

	// 2. App Java trust roots: if the app configured its own
	//    -Djavax.net.ssl.trustStore in JAVA_TOOL_OPTIONS or _JAVA_OPTIONS,
	//    preserve that store's roots; otherwise read the app image's JDK
	//    cacerts (JKS or passwordless PKCS12).
	tsPath, tsPass := parseJavaTrustStoreOptions(env["JAVA_TOOL_OPTIONS"], env["_JAVA_OPTIONS"])
	if tsPath != "" && !strings.HasPrefix(tsPath, KeployTLSMountPath) {
		if data, ok := reader.ReadFile(tsPath); ok {
			if pemBytes, ok := pTls.ExtractCertsFromKeystore(data, tsPass); ok {
				out.javaBundle = pemBytes
			}
		}
	}
	if len(out.javaBundle) == 0 {
		for _, cacertsPath := range candidateJavaCacertsPaths(env) {
			if data, ok := reader.ReadFile(cacertsPath); ok {
				if pemBytes, ok := pTls.ExtractCertsFromKeystore(data, "changeit"); ok {
					out.javaBundle = pemBytes
					break
				}
			}
		}
	}

	// 3. App NODE_EXTRA_CA_CERTS, if explicitly configured by the app.
	if nodeCA := strings.TrimSpace(env["NODE_EXTRA_CA_CERTS"]); nodeCA != "" && !strings.HasPrefix(nodeCA, KeployTLSMountPath) {
		if data, ok := reader.ReadFile(nodeCA); ok {
			out.nodeExtraBundle = pTls.DeduplicatePEMBundles(data)
		}
	}

	if out.empty() {
		return nil
	}
	return out
}

func candidateCertifiPaths(env map[string]string) []string {
	var paths []string
	pyVers := []string{"python3.14", "python3.13", "python3.12", "python3.11", "python3.10", "python3.9", "python3.8"}
	if venv := strings.TrimSpace(env["VIRTUAL_ENV"]); venv != "" {
		for _, v := range pyVers {
			paths = append(paths, path.Join(venv, "lib", v, "site-packages", "certifi", "cacert.pem"))
		}
	}
	for _, base := range []string{"/usr/local/lib", "/usr/lib", "/opt/venv/lib", "/venv/lib", "/app/.venv/lib"} {
		for _, v := range pyVers {
			paths = append(paths, path.Join(base, v, "site-packages", "certifi", "cacert.pem"))
		}
	}
	paths = append(paths, "/usr/lib/python3/dist-packages/certifi/cacert.pem")
	return paths
}

func candidateJavaCacertsPaths(env map[string]string) []string {
	var paths []string
	if jh := strings.TrimSpace(env["JAVA_HOME"]); jh != "" {
		paths = append(paths,
			path.Join(jh, "lib", "security", "cacerts"),
			path.Join(jh, "jre", "lib", "security", "cacerts"),
		)
	}
	paths = append(paths,
		"/opt/java/openjdk/lib/security/cacerts",
		"/etc/ssl/certs/java/cacerts",
		"/etc/ssl/certs/adoptium/cacerts",
		"/usr/lib/jvm/default-jvm/lib/security/cacerts",
		"/usr/lib/jvm/java-21-openjdk-amd64/lib/security/cacerts",
		"/usr/lib/jvm/java-21-openjdk-arm64/lib/security/cacerts",
		"/usr/lib/jvm/java-17-openjdk-amd64/lib/security/cacerts",
		"/usr/lib/jvm/java-17-openjdk-arm64/lib/security/cacerts",
		"/usr/lib/jvm/java-11-openjdk-amd64/lib/security/cacerts",
		"/usr/lib/jvm/java-11-openjdk-arm64/lib/security/cacerts",
	)
	return paths
}

// parseJavaTrustStoreOptions extracts the last -Djavax.net.ssl.trustStore and
// -Djavax.net.ssl.trustStorePassword flags from JVM option strings.
func parseJavaTrustStoreOptions(optionStrings ...string) (trustStorePath, password string) {
	password = "changeit"
	for _, raw := range optionStrings {
		for _, tok := range strings.Fields(raw) {
			switch {
			case strings.HasPrefix(tok, "-Djavax.net.ssl.trustStore="):
				trustStorePath = strings.TrimPrefix(tok, "-Djavax.net.ssl.trustStore=")
			case strings.HasPrefix(tok, "-Djavax.net.ssl.trustStorePassword="):
				password = strings.TrimPrefix(tok, "-Djavax.net.ssl.trustStorePassword=")
			}
		}
	}
	return trustStorePath, password
}

// extractServiceEnvMap reads all environment key/value pairs from a compose
// service YAML node (supporting both sequence and mapping styles and aliases).
func extractServiceEnvMap(serviceNode *yaml.Node) map[string]string {
	out := make(map[string]string)
	if serviceNode == nil || serviceNode.Kind != yaml.MappingNode {
		return out
	}
	var envNode *yaml.Node
	for i := 0; i+1 < len(serviceNode.Content); i += 2 {
		if serviceNode.Content[i].Value == "environment" {
			envNode = aliasTarget(serviceNode.Content[i+1])
			break
		}
	}
	if envNode == nil {
		return out
	}
	switch envNode.Kind {
	case yaml.SequenceNode:
		for _, elem := range envNode.Content {
			val := aliasTarget(elem).Value
			if k, v, ok := strings.Cut(val, "="); ok {
				out[strings.TrimSpace(k)] = v
			} else if k := strings.TrimSpace(val); k != "" {
				if hv, ok := os.LookupEnv(k); ok {
					out[k] = hv
				}
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(envNode.Content); i += 2 {
			k := strings.TrimSpace(aliasTarget(envNode.Content[i]).Value)
			vNode := aliasTarget(envNode.Content[i+1])
			if k == "" {
				continue
			}
			if vNode.Tag == "!!null" {
				if hv, ok := os.LookupEnv(k); ok {
					out[k] = hv
				}
				continue
			}
			out[k] = vNode.Value
		}
	}
	return out
}

// extractServiceBindMounts parses host bind mounts from a compose service's
// volumes list (both short "host:container[:opts]" and long mapping forms).
func extractServiceBindMounts(serviceNode *yaml.Node, projectDir string) []bindMount {
	if serviceNode == nil || serviceNode.Kind != yaml.MappingNode {
		return nil
	}
	var volNode *yaml.Node
	for i := 0; i+1 < len(serviceNode.Content); i += 2 {
		if serviceNode.Content[i].Value == "volumes" {
			volNode = aliasTarget(serviceNode.Content[i+1])
			break
		}
	}
	if volNode == nil || volNode.Kind != yaml.SequenceNode {
		return nil
	}
	var mounts []bindMount
	for _, elem := range volNode.Content {
		n := aliasTarget(elem)
		switch n.Kind {
		case yaml.ScalarNode:
			hostSrc, target, ok := parseShortBindMount(n.Value, projectDir)
			if ok {
				mounts = append(mounts, bindMount{hostPath: hostSrc, containerPath: target})
			}
		case yaml.MappingNode:
			var mType, src, target string
			for i := 0; i+1 < len(n.Content); i += 2 {
				k := aliasTarget(n.Content[i]).Value
				v := aliasTarget(n.Content[i+1]).Value
				switch k {
				case "type":
					mType = v
				case "source":
					src = v
				case "target":
					target = v
				}
			}
			src = strings.TrimSpace(expandSimpleComposeVars(src))
			target = strings.TrimSpace(expandSimpleComposeVars(target))
			if (mType == "" || mType == "bind") && src != "" && target != "" {
				isWinDrive := len(src) >= 3 && ((src[0] >= 'A' && src[0] <= 'Z') || (src[0] >= 'a' && src[0] <= 'z')) && src[1] == ':' && (src[2] == '\\' || src[2] == '/')
				if !isWinDrive && !filepath.IsAbs(src) && projectDir != "" {
					src = filepath.Join(projectDir, src)
				}
				hostOut := src
				if !isWinDrive {
					hostOut = filepath.Clean(src)
				}
				mounts = append(mounts, bindMount{hostPath: hostOut, containerPath: path.Clean(target)})
			}
		}
	}
	return mounts
}

func parseShortBindMount(spec, projectDir string) (hostPath, containerPath string, ok bool) {
	spec = strings.TrimSpace(expandSimpleComposeVars(spec))
	var src, target string
	isWinDrive := len(spec) >= 3 && ((spec[0] >= 'A' && spec[0] <= 'Z') || (spec[0] >= 'a' && spec[0] <= 'z')) && spec[1] == ':' && (spec[2] == '\\' || spec[2] == '/')
	// Handle Windows drive-letter prefix (e.g. C:\certs:/app/certs:ro).
	if isWinDrive {
		rest := spec[2:]
		idx := strings.IndexByte(rest, ':')
		if idx <= 0 {
			return "", "", false
		}
		src = spec[:2+idx]
		tail := rest[idx+1:]
		if colon := strings.IndexByte(tail, ':'); colon >= 0 {
			target = tail[:colon]
		} else {
			target = tail
		}
	} else {
		parts := strings.Split(spec, ":")
		if len(parts) < 2 {
			return "", "", false
		}
		src, target = parts[0], parts[1]
		// Skip named Docker volumes (no path separator and not "." or "..").
		if !strings.HasPrefix(src, "/") && !strings.HasPrefix(src, ".") && !strings.Contains(src, "/") && !strings.Contains(src, "\\") {
			return "", "", false
		}
	}
	if src == "" || target == "" {
		return "", "", false
	}
	if !isWinDrive && !filepath.IsAbs(src) && projectDir != "" {
		src = filepath.Join(projectDir, src)
	}
	return filepath.Clean(src), path.Clean(target), true
}

var composeVarRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-?])([^}]*))?\}`)

func expandSimpleComposeVars(s string) string {
	return composeVarRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := composeVarRe.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		name, op, def := sub[1], sub[2], sub[3]
		val, exists := os.LookupEnv(name)
		switch op {
		case ":-":
			if exists && val != "" {
				return val
			}
			return def
		case "-":
			if exists {
				return val
			}
			return def
		case "":
			if exists {
				return val
			}
			return ""
		default:
			if exists {
				return val
			}
			return match
		}
	})
}

func candidateComposeImages(serviceNode *yaml.Node, serviceName, projectDir string) []string {
	var imgs []string
	if serviceNode != nil && serviceNode.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(serviceNode.Content); i += 2 {
			if serviceNode.Content[i].Value == "image" {
				if img := strings.TrimSpace(expandSimpleComposeVars(aliasTarget(serviceNode.Content[i+1]).Value)); img != "" {
					imgs = append(imgs, img)
				}
				break
			}
		}
	}
	if projectDir != "" && serviceName != "" {
		proj := sanitizeComposeProjectName(filepath.Base(projectDir))
		if proj != "" {
			imgs = append(imgs, proj+"-"+serviceName, proj+"_"+serviceName)
		}
	}
	return imgs
}

func sanitizeComposeProjectName(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return strings.TrimLeft(b.String(), "-_")
}

// attachAppTrustToAgent extracts the target app container's existing trust
// roots (from host bind mounts and, when the Docker daemon has the image, from
// the image filesystem + image ENV) and mounts them read-only into keploy-agent
// at /tmp/keploy-app-tls so setupSharedVolume merges them with Keploy's MITM CA.
// Returns hasNodeExtra when the app had its own NODE_EXTRA_CA_CERTS.
func (idc *Impl) attachAppTrustToAgent(compose *Compose, serviceNode, keployServiceNode *yaml.Node, serviceName string) (hasNodeExtra bool) {
	if compose == nil || serviceNode == nil || keployServiceNode == nil {
		return false
	}
	projectDir := compose.composeDir
	if projectDir == "" {
		if cwd, err := os.Getwd(); err == nil {
			projectDir = cwd
		}
	}

	composeEnv := extractServiceEnvMap(serviceNode)
	mounts := extractServiceBindMounts(serviceNode, projectDir)
	extraImages := candidateComposeImages(serviceNode, serviceName, projectDir)
	for _, extra := range compose.extraFiles {
		if extra == nil || extra.Services.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(extra.Services.Content); i += 2 {
			if extra.Services.Content[i].Value != serviceName {
				continue
			}
			extraNode := aliasTarget(extra.Services.Content[i+1])
			for k, v := range extractServiceEnvMap(extraNode) {
				composeEnv[k] = v
			}
			mounts = append(mounts, extractServiceBindMounts(extraNode, projectDir)...)
			extraImages = append(candidateComposeImages(extraNode, serviceName, ""), extraImages...)
		}
	}

	var backing appFileReader
	mergedEnv := make(map[string]string, len(composeEnv))

	// When a live Docker client is available, inspect the app image for its
	// baked-in ENV (e.g. JAVA_HOME, SSL_CERT_FILE, REQUESTS_CA_BUNDLE) and
	// open an unstarted ephemeral container to read trust files via
	// CopyFromContainer.
	if idc.APIClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), appTrustExtractTimeout)
		defer cancel()
		for _, img := range extraImages {
			inspect, err := idc.ImageInspect(ctx, img)
			if err != nil {
				continue
			}
			if inspect.Config != nil {
				for _, kv := range inspect.Config.Env {
					if k, v, ok := strings.Cut(kv, "="); ok {
						mergedEnv[k] = v
					}
				}
			}
			created, err := idc.ContainerCreate(ctx, &container.Config{Image: img}, nil, nil, nil, "")
			if err == nil && created.ID != "" {
				defer func(cid string) {
					rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer rmCancel()
					_ = idc.ContainerRemove(rmCtx, cid, container.RemoveOptions{Force: true})
				}(created.ID)
				backing = &dockerImageReader{ctx: ctx, idc: idc, containerID: created.ID}
			}
			break
		}
	}

	// Compose environment overrides image ENV.
	for k, v := range composeEnv {
		mergedEnv[k] = v
	}

	reader := &bindMountReader{mounts: mounts, backing: backing}
	bundles := extractAppTrustFromReader(mergedEnv, reader)
	if bundles.empty() {
		return false
	}

	stageParent := compose.composeDir
	if stageParent == "" {
		stageParent = os.TempDir()
	}
	stageDir, err := stageAppTrustDir(stageParent, bundles)
	if err != nil && stageParent != os.TempDir() {
		stageDir, err = stageAppTrustDir(os.TempDir(), bundles)
	}
	if err != nil {
		if idc.logger != nil {
			idc.logger.Debug("could not stage extracted app CA bundles; falling back to agent system roots",
				zap.Error(err))
		}
		return false
	}

	compose.CleanupAppTLSDir()
	compose.appTLSDir = stageDir
	idc.addServiceListProperty(keployServiceNode, "volumes", fmt.Sprintf("%s:%s:ro", stageDir, keployAppTLSMountPath))
	idc.addServiceEnvVar(keployServiceNode, pTls.EnvAppTLSDir, keployAppTLSMountPath)
	return len(bundles.nodeExtraBundle) > 0
}

func stageAppTrustDir(parentDir string, bundles *appTrustBundles) (string, error) {
	absParent, err := filepath.Abs(parentDir)
	if err != nil {
		return "", err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	dir := filepath.Join(absParent, fmt.Sprintf(".keploy-app-tls-%d-%s", os.Getpid(), hex.EncodeToString(rnd[:])))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Ensure 0755 regardless of process umask so non-root containers can traverse.
	if err := os.Chmod(dir, 0o755); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	writeOne := func(name string, data []byte) error {
		if len(data) == 0 {
			return nil
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
		return os.Chmod(p, 0o644)
	}
	if err := writeOne(pTls.AppCAPEMFile, bundles.pemBundle); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := writeOne(pTls.AppJavaCAPEMFile, bundles.javaBundle); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := writeOne(pTls.AppNodeCAPEMFile, bundles.nodeExtraBundle); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
