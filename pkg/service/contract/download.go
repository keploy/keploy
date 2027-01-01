// Package contract manages OpenAPI contracts for recorded HTTP traffic.
package contract

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/platform/yaml"
	"go.keploy.io/server/v3/pkg/service/contract/provider"
	"go.uber.org/zap"
	yamlLib "gopkg.in/yaml.v3"
)

func (s *contract) forEachConsumer(ctx context.Context, repository string, visit func(string, config.Mappings) error) error {
	self := s.config.Contract.Mappings.Self
	if err := oneFolderName("contract.mappings.self", self); err != nil {
		return err
	}
	repository, err := filepath.Abs(repository)
	if err != nil {
		return err
	}
	entries, err := setDirs(repository, nil)
	if err != nil {
		return fmt.Errorf("list consumer checkouts in %q: %w", repository, err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		checkout := filepath.Join(repository, entry)
		data, err := yaml.ReadRecordingFileF(ctx, s.logger, checkout, filepath.Join(checkout, "keploy", "schema"), "serviceMappings", yaml.FormatYAML)
		var mappings config.Mappings
		if err == nil {
			err = yamlLib.Unmarshal(data, &mappings)
		}
		if err != nil {
			return fmt.Errorf("read %s's serviceMappings.yaml: %w", entry, err)
		}
		if _, found := mappings.ServicesMapping[self]; !found {
			continue
		}
		if err := oneFolderName(fmt.Sprintf("self in %s's serviceMappings.yaml", entry), mappings.Self); err != nil {
			return err
		}
		if err := visit(checkout, mappings); err != nil {
			return fmt.Errorf("download expectations for %s: %w", mappings.Self, err)
		}
	}
	return nil
}

// DownloadTests collects the consumer expectations for the current provider.
func (s *contract) DownloadTests(ctx context.Context) error {
	root := provider.TestsRoot(s.config.Path)
	repository := filepath.Join(filepath.Dir(root), "..", "VirtualCPR")
	self := s.config.Contract.Mappings.Self
	selected := s.config.Contract.Services
	var files []string
	found := make(map[string]bool)
	err := s.forEachConsumer(ctx, repository, func(checkout string, mappings config.Mappings) error {
		service := mappings.Self
		if len(selected) > 0 && !slices.Contains(selected, service) {
			return nil
		}
		if found[service] {
			return fmt.Errorf("multiple consumer checkouts declare self %q", service)
		}
		src := filepath.Join(checkout, "keploy", "schema", "mocks", self)
		dst := filepath.Join(root, "contracts", "consumer", service)
		sets, err := mockSets(checkout, src)
		if err != nil {
			return err
		}
		if len(sets) == 0 {
			return fmt.Errorf("no mock sets in %q", src)
		}
		for _, set := range sets {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := yaml.ReadRecordingFileF(ctx, s.logger, checkout, filepath.Join(src, set), "mocks", yaml.FormatYAML)
			if err != nil {
				return fmt.Errorf("read %s/mocks.yaml: %w", set, err)
			}
			if err := yaml.WriteRecordingFileF(ctx, s.logger, root, filepath.Join(dst, set), "mocks", data, false, yaml.FormatYAML); err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(filepath.Join(service, set, "mocks.yaml")))
		}
		found[service] = true
		s.logger.Info("Downloaded consumer contracts", zap.String("consumer", service), zap.Int("sets", len(sets)))
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range selected {
		if !found[name] {
			return fmt.Errorf("no consumer expectations from %q for %q in %s", name, self, repository)
		}
	}
	if len(found) == 0 {
		return fmt.Errorf("no consumer expectations for %q in %s, check consumer service mappings", self, repository)
	}
	return s.writeContractIndex(ctx, "consumer", files)
}

func mockSets(checkout, src string) ([]string, error) {
	dir, err := yaml.OpenInRecording(checkout, src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var sets []string
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			continue
		}
		if !entry.IsDir() {
			info, err := yaml.StatInRecording(checkout, filepath.Join(src, entry.Name()))
			if err != nil {
				return nil, fmt.Errorf("cannot follow a symbolic link in %q: %w", src, err)
			}
			if !info.IsDir() {
				continue
			}
		}
		sets = append(sets, entry.Name())
	}
	slices.Sort(sets)
	return sets, nil
}
