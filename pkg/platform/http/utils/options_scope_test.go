package utils

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// What the app's own command (after the image) says is the app's: a
// `go test -p 1` there is the test command's parallelism, not a port, and
// an argument spelled like --network, --add-host or --dns is the app's too.
// Taken out, the command the container ran was not the user's, and keploy's
// proven exec refused every `docker run ... go test -p 1`.
func TestExtractorsLeaveTheContainersCommandAlone(t *testing.T) {
	cmd := "docker run --rm -p 8080:80 --network shop --add-host db:10.0.0.2 --dns 10.0.0.53 --name app img:1 " +
		"go test -mod=vendor -p 1 ./... -args --network x --add-host y:1.2.3.4 --dns 9.9.9.9 --publish 1:1"
	cleaned, ports, networks := ExtractDockerFlags(cmd)
	cleaned, hosts := ExtractAddHosts(cleaned)
	cleaned, dns := ExtractDNSFlags(cleaned)
	want := "docker run --rm --name app img:1 go test -mod=vendor -p 1 ./... -args --network x --add-host y:1.2.3.4 --dns 9.9.9.9 --publish 1:1"
	if cleaned != want {
		t.Fatalf("cleaned\n %q\nwant\n %q", cleaned, want)
	}
	if !reflect.DeepEqual(ports, []string{"-p 8080:80"}) || !reflect.DeepEqual(networks, []string{"shop"}) {
		t.Fatalf("ports %q networks %q, want only docker run's own", ports, networks)
	}
	if !reflect.DeepEqual(hosts, []string{"db:10.0.0.2"}) || !reflect.DeepEqual(dns, models.AppDNS{Servers: []string{"10.0.0.53"}}) {
		t.Fatalf("hosts %q dns %+v, want only docker run's own", hosts, dns)
	}
	// Commands that are not `docker run` (such as `docker start` or
	// `docker compose`) are returned unchanged so compose's `-p` project name
	// is never stripped even if a caller skips its own command-type guard.
	for _, nonRun := range []string{
		"docker start -p 1 app",
		"docker compose -p proj up",
		"docker compose -p proj run svc",
	} {
		if c, p, n := ExtractDockerFlags(nonRun); c != nonRun || len(p) != 0 || len(n) != 0 {
			t.Fatalf("non-run command %q: got %q ports=%q networks=%q, want unchanged", nonRun, c, p, n)
		}
	}
}

func TestExtractorsByShellWord(t *testing.T) {
	t.Run("quoted-values-containing-flags-stay-intact", func(t *testing.T) {
		cmd := `docker run --rm -e GOFLAGS="-mod=vendor -p 1" --env="EXTRA=--network evil --add-host a:1.2.3.4 --dns 1.1.1.1" -e'MORE=-p 2 --net bad' -p 8080:80 img:1`
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		cleaned, hosts := ExtractAddHosts(cleaned)
		cleaned, dns := ExtractDNSFlags(cleaned)

		want := `docker run --rm -e GOFLAGS="-mod=vendor -p 1" --env="EXTRA=--network evil --add-host a:1.2.3.4 --dns 1.1.1.1" -e'MORE=-p 2 --net bad' img:1`
		if cleaned != want {
			t.Fatalf("cleaned:\n  %q\nwant:\n  %q", cleaned, want)
		}
		if !reflect.DeepEqual(ports, []string{"-p 8080:80"}) {
			t.Fatalf("ports = %q, want [-p 8080:80]", ports)
		}
		if len(networks) != 0 || len(hosts) != 0 || !dns.Empty() {
			t.Fatalf("unexpected extractions from quoted values: networks=%q hosts=%q dns=%+v", networks, hosts, dns)
		}
	})

	t.Run("equals-and-attached-short-forms", func(t *testing.T) {
		cmd := `docker run --rm --publish=8080:80 -p=9090:90 -p7070:70 --publish="127.0.0.1:6060:60" --network=shop --net='back' --add-host=a.local:10.0.0.2 --dns=8.8.8.8 --dns-search=svc.local --dns-option=ndots:2 --dns-opt=rotate img:1`
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		cleaned, hosts := ExtractAddHosts(cleaned)
		cleaned, dns := ExtractDNSFlags(cleaned)

		if cleaned != "docker run --rm img:1" {
			t.Fatalf("cleaned = %q, want %q", cleaned, "docker run --rm img:1")
		}
		wantPorts := []string{"-p 8080:80", "-p 9090:90", "-p 7070:70", "-p 127.0.0.1:6060:60"}
		if !reflect.DeepEqual(ports, wantPorts) {
			t.Fatalf("ports = %q, want %q", ports, wantPorts)
		}
		if !reflect.DeepEqual(networks, []string{"shop", "back"}) {
			t.Fatalf("networks = %q, want [shop back]", networks)
		}
		if !reflect.DeepEqual(hosts, []string{"a.local:10.0.0.2"}) {
			t.Fatalf("hosts = %q, want [a.local:10.0.0.2]", hosts)
		}
		wantDNS := models.AppDNS{
			Servers: []string{"8.8.8.8"},
			Search:  []string{"svc.local"},
			Options: []string{"ndots:2", "rotate"},
		}
		if !reflect.DeepEqual(dns, wantDNS) {
			t.Fatalf("dns = %+v, want %+v", dns, wantDNS)
		}
	})

	t.Run("combined-short-flags-preserve-boolean-prefix", func(t *testing.T) {
		cmd := "docker run -itp 8080:80 -dp=9090:90 -dtp7070:70 -Pp 6060:60 -P img:1"
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		if cleaned != "docker run -it -d -dt -P -P img:1" {
			t.Fatalf("cleaned = %q, want %q", cleaned, "docker run -it -d -dt -P -P img:1")
		}
		wantPorts := []string{"-p 8080:80", "-p 9090:90", "-p 7070:70", "-p 6060:60"}
		if !reflect.DeepEqual(ports, wantPorts) {
			t.Fatalf("ports = %q, want %q", ports, wantPorts)
		}
		if len(networks) != 0 {
			t.Fatalf("networks = %q, want empty", networks)
		}
	})

	t.Run("values-starting-with-dash-on-other-flags-ignored", func(t *testing.T) {
		cmd := "docker run --entrypoint -p --label --network=evil -l -p -e -p=1:1 --env --add-host=x:1 --label --dns=1.1.1.1 -p 8080:80 img:1"
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		cleaned, hosts := ExtractAddHosts(cleaned)
		cleaned, dns := ExtractDNSFlags(cleaned)

		want := "docker run --entrypoint -p --label --network=evil -l -p -e -p=1:1 --env --add-host=x:1 --label --dns=1.1.1.1 img:1"
		if cleaned != want {
			t.Fatalf("cleaned:\n  %q\nwant:\n  %q", cleaned, want)
		}
		if !reflect.DeepEqual(ports, []string{"-p 8080:80"}) {
			t.Fatalf("ports = %q, want [-p 8080:80]", ports)
		}
		if len(networks) != 0 || len(hosts) != 0 || !dns.Empty() {
			t.Fatalf("unexpected extractions: networks=%q hosts=%q dns=%+v", networks, hosts, dns)
		}
	})

	t.Run("values-starting-with-dash-on-extracted-flags", func(t *testing.T) {
		cmd := "docker run --network -my-net --add-host -host:1.2.3.4 --dns -1.2.3.4 -p -8080:80 img:1"
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		cleaned, hosts := ExtractAddHosts(cleaned)
		cleaned, dns := ExtractDNSFlags(cleaned)

		if cleaned != "docker run img:1" {
			t.Fatalf("cleaned = %q, want %q", cleaned, "docker run img:1")
		}
		if !reflect.DeepEqual(ports, []string{"-p -8080:80"}) {
			t.Fatalf("ports = %q, want [-p -8080:80]", ports)
		}
		if !reflect.DeepEqual(networks, []string{"-my-net"}) {
			t.Fatalf("networks = %q, want [-my-net]", networks)
		}
		if !reflect.DeepEqual(hosts, []string{"-host:1.2.3.4"}) {
			t.Fatalf("hosts = %q, want [-host:1.2.3.4]", hosts)
		}
		if !reflect.DeepEqual(dns, models.AppDNS{Servers: []string{"-1.2.3.4"}}) {
			t.Fatalf("dns = %+v, want Servers:[-1.2.3.4]", dns)
		}
	})

	t.Run("unterminated-quote-returns-unchanged", func(t *testing.T) {
		cmd := `docker run -p 8080:80 -e "unterminated img:1`
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		if cleaned != cmd || len(ports) != 0 || len(networks) != 0 {
			t.Fatalf("unterminated quote: cleaned=%q ports=%q networks=%q, want unchanged", cleaned, ports, networks)
		}
	})

	t.Run("sudo-global-flags-container-run-and-line-continuation", func(t *testing.T) {
		cmd := "sudo -u root docker -H tcp://127.0.0.1:2375 container run --rm \\\n  -p=8080:80 -itp 9090:90 --network=shop img:1 go test -p 1"
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		want := "sudo -u root docker -H tcp://127.0.0.1:2375 container run --rm -it img:1 go test -p 1"
		if cleaned != want {
			t.Fatalf("cleaned:\n  %q\nwant:\n  %q", cleaned, want)
		}
		if !reflect.DeepEqual(ports, []string{"-p 8080:80", "-p 9090:90"}) || !reflect.DeepEqual(networks, []string{"shop"}) {
			t.Fatalf("ports=%q networks=%q", ports, networks)
		}
	})

	// A word before a taken option keeps every byte: an escaped blank at its
	// end (FOO=bar\<space>) or an escaped backslash before a raw newline is
	// that word's. Taking it glued the image onto the env value, and docker
	// ran the container's command as the image.
	t.Run("word-before-a-taken-option-keeps-its-escaped-end", func(t *testing.T) {
		for _, c := range []struct{ cmd, want string }{
			{`docker run -e FOO=bar\  --network shop img sh -c x`, `docker run -e FOO=bar\  img sh -c x`},
			{`docker run -e FOO=bar\  -p 8080:80 img sh -c x`, `docker run -e FOO=bar\  img sh -c x`},
			{"docker run --label x=y\\\t --add-host a:1.2.3.4 img", "docker run --label x=y\\\t img"},
			{"docker run -e X=a\\\\\n-p 8080:80 img", "docker run -e X=a\\\\ img"},
		} {
			cleaned, _, _ := ExtractDockerFlags(c.cmd)
			cleaned, _ = ExtractAddHosts(cleaned)
			if cleaned != c.want {
				t.Errorf("%q: cleaned %q, want %q", c.cmd, cleaned, c.want)
			}
		}
	})

	t.Run("nothing-after-the-end-of-options-marker", func(t *testing.T) {
		cleaned, ports, networks := ExtractDockerFlags("docker run --rm -p 1:1 -- img -p 2:2 --network n")
		if cleaned != "docker run --rm -- img -p 2:2 --network n" || !reflect.DeepEqual(ports, []string{"-p 1:1"}) || len(networks) != 0 {
			t.Fatalf("cleaned %q ports %q networks %q", cleaned, ports, networks)
		}
	})

	t.Run("a-value-flag-with-no-value-is-left", func(t *testing.T) {
		for _, cmd := range []string{"docker run --rm --network", "docker run --rm -p", "docker run -itp", "docker run --rm --add-host", "docker run --dns"} {
			cleaned, ports, networks := ExtractDockerFlags(cmd)
			cleaned, hosts := ExtractAddHosts(cleaned)
			cleaned, dns := ExtractDNSFlags(cleaned)
			if cleaned != cmd || len(ports)+len(networks)+len(hosts) != 0 || !dns.Empty() {
				t.Errorf("%q: cleaned %q ports %q networks %q hosts %q dns %+v", cmd, cleaned, ports, networks, hosts, dns)
			}
		}
	})

	t.Run("a-lone-dash-ends-the-options", func(t *testing.T) {
		if cleaned, ports, _ := ExtractDockerFlags("docker run --rm - -p 1:1"); cleaned != "docker run --rm - -p 1:1" || len(ports) != 0 {
			t.Fatalf("cleaned %q ports %q", cleaned, ports)
		}
	})

	// A boolean cluster with its value (-d=true) takes no value word, as
	// DockerRunOptionsEnd and docker read it: -d=p is d's "p", not -p.
	t.Run("boolean-cluster-with-its-value-takes-no-word", func(t *testing.T) {
		cmd := "docker run -d=p img go test -p 1"
		if cleaned, ports, _ := ExtractDockerFlags(cmd); cleaned != cmd || len(ports) != 0 {
			t.Fatalf("cleaned %q ports %q", cleaned, ports)
		}
	})

	// The booleans left of a combined word are written back as the one word
	// they were: quoted where they need it, never as shell code.
	t.Run("cluster-booleans-written-back-quoted", func(t *testing.T) {
		for _, c := range []struct{ cmd, want string }{
			{`docker run '-$(id)p' 8080:80 img`, `docker run '-$(id)' img`},
			{`docker run "-i t"p 8080:80 img`, `docker run '-i t' img`},
			{`docker run -it"p" 8080:80 img`, `docker run -it img`},
		} {
			if cleaned, ports, _ := ExtractDockerFlags(c.cmd); cleaned != c.want || !reflect.DeepEqual(ports, []string{"-p 8080:80"}) {
				t.Errorf("%q: cleaned %q ports %q, want %q", c.cmd, cleaned, ports, c.want)
			}
		}
	})

	// Empty option values (--network=, -p "", --publish=, --add-host=, --dns=)
	// must not be extracted into empty flags that shift the agent's docker args.
	t.Run("empty-values-are-skipped", func(t *testing.T) {
		cmd := `docker run --network= -p "" --publish= --add-host= --dns= --dns-search="" --dns-option= -p 8080:80 img:1`
		cleaned, ports, networks := ExtractDockerFlags(cmd)
		cleaned, hosts := ExtractAddHosts(cleaned)
		cleaned, dns := ExtractDNSFlags(cleaned)

		want := `docker run --network= -p "" --publish= --add-host= --dns= --dns-search="" --dns-option= img:1`
		if cleaned != want {
			t.Fatalf("cleaned:\n  %q\nwant:\n  %q", cleaned, want)
		}
		if !reflect.DeepEqual(ports, []string{"-p 8080:80"}) || len(networks) != 0 || len(hosts) != 0 || !dns.Empty() {
			t.Fatalf("unexpected empty-value extraction: ports=%q networks=%q hosts=%q dns=%+v", ports, networks, hosts, dns)
		}
	})
}
