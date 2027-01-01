// Package provider validates consumer expectations against provider contracts.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/utils"
	"gopkg.in/yaml.v3"
)

// TestsRoot returns the tests directory beside the service's keploy recording.
func TestsRoot(recording string) string {
	if filepath.Base(recording) == "keploy" {
		recording = filepath.Dir(filepath.Clean(recording))
	}
	return filepath.Join(recording, "tests")
}

type endpoint struct {
	method string
	path   string
}

type contract struct {
	endpoint
	name string
	op   *openapi3.Operation
}

func loadContracts(ctx context.Context, tests, role string, selected []string) ([]contract, error) {
	root, err := utils.OpenRecordingDir(tests)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	dir, err := root.OpenRoot(filepath.Join("contracts", role))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()

	files, err := contractFiles(ctx, root, dir, role)
	if err != nil {
		return nil, err
	}
	var contracts []contract
	found := make(map[string]bool)
	for _, path := range files {
		group, _, _ := strings.Cut(path, "/")
		if len(selected) > 0 && !slices.Contains(selected, group) {
			continue
		}
		docs, err := readContracts(ctx, dir, path)
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", role, path, err)
		}
		found[group] = true
		contracts = append(contracts, docs...)
	}
	for _, name := range selected {
		if !found[name] {
			return nil, fmt.Errorf("no %s contracts for %q", role, name)
		}
	}
	if len(contracts) == 0 {
		return nil, fmt.Errorf("no %s contracts in %s", role, dir.Name())
	}
	return contracts, nil
}

func contractFiles(ctx context.Context, root, dir *os.Root, role string) ([]string, error) {
	var files []string
	index := filepath.Join("contracts", role+"-files.yaml")
	file, _, err := safeyaml.OpenFileIn(root, index, 0)
	if err == nil {
		defer func() { _ = file.Close() }()
		if err := yaml.NewDecoder(file).Decode(&files); err != nil {
			return nil, fmt.Errorf("read %s: %w", index, err)
		}
		return files, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}

	// Hand-written contracts have no generated file list.
	err = fs.WalkDir(dir.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			info, err := dir.Stat(path)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return fmt.Errorf("copy linked directory %q into the %s contracts folder", path, role)
			}
		}
		ext := filepath.Ext(path)
		if !entry.IsDir() && (ext == ".yaml" || ext == ".yml") {
			files = append(files, path)
		}
		return ctx.Err()
	})
	return files, err
}

func readContracts(ctx context.Context, root *os.Root, path string) ([]contract, error) {
	file, _, err := safeyaml.OpenFileIn(root, path, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	decoder := yaml.NewDecoder(file)
	var contracts []contract
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var node yaml.Node
		if err := decoder.Decode(&node); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("document %d: %w", n, err)
		}
		data, err := yaml.Marshal(&node)
		if err != nil {
			return nil, err
		}
		doc, err := openapi3.NewLoader().LoadFromData(data)
		if err == nil {
			err = doc.Validate(ctx, openapi3.DisableExamplesValidation())
		}
		if err != nil {
			return nil, fmt.Errorf("invalid OpenAPI document %d: %w", n, utils.WithholdInput(err))
		}
		ops := operations(doc, fmt.Sprintf("%s#%d (%s)", path, n, doc.Info.Title))
		if len(ops) == 0 {
			return nil, fmt.Errorf("document %d has no HTTP operations", n)
		}
		contracts = append(contracts, ops...)
	}
	if len(contracts) == 0 {
		return nil, fmt.Errorf("empty contract file")
	}
	return contracts, nil
}

func operations(doc *openapi3.T, name string) []contract {
	var result []contract
	paths := doc.Paths.Map()
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		item := paths[path]
		ops := item.Operations()
		for _, method := range slices.Sorted(maps.Keys(ops)) {
			op := ops[method]
			for _, param := range item.Parameters {
				p := param.Value
				if op.Parameters.GetByInAndName(p.In, p.Name) == nil {
					op.Parameters = append(op.Parameters, param)
				}
			}
			result = append(result, contract{endpoint{method, path}, name, op})
		}
	}
	return result
}
