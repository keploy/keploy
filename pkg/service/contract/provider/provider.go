// Package provider validates consumer expectations against provider contracts.
package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"go.keploy.io/server/v3/config"
	"go.keploy.io/server/v3/pkg/matcher/schema"
	"go.uber.org/zap"
)

type provider struct {
	logger *zap.Logger
	config *config.Config
}

// New creates a provider-driven contract validator.
func New(logger *zap.Logger, cfg *config.Config) Service {
	return &provider{logger: logger, config: cfg}
}

func (s *provider) ValidateSchema(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root := TestsRoot(s.config.Path)
	tests, err := loadContracts(ctx, root, "provider", s.config.Contract.Tests)
	if err != nil {
		return fmt.Errorf("load provider contracts (run contract generate --driven provider): %w", err)
	}
	mocks, err := loadContracts(ctx, root, "consumer", s.config.Contract.Services)
	if err != nil {
		return fmt.Errorf("load consumer contracts (run contract download --driven provider): %w", err)
	}
	index := make(map[endpoint][]contract)
	for _, test := range tests {
		index[test.endpoint] = append(index[test.endpoint], test)
	}

	var passed, failed, missed int
	for _, mock := range mocks {
		for _, status := range slices.Sorted(maps.Keys(mock.op.Responses.Map())) {
			if err := ctx.Err(); err != nil {
				return err
			}
			candidates := index[mock.endpoint]
			test, problem := bestMatch(mock, status, candidates)
			log := s.logger.With(zap.String("expectation", mock.name), zap.String("method", mock.method),
				zap.String("path", mock.path), zap.String("status", status))
			switch {
			case len(candidates) == 0:
				missed++
				log.Warn("No provider contract for consumer endpoint")
			case problem != "":
				failed++
				log.Warn("Incompatible provider contract", zap.String("contract", test), zap.String("reason", problem))
			default:
				passed++
				log.Debug("Provider contract matched", zap.String("contract", test))
			}
		}
	}
	s.logger.Info("Provider contract results", zap.String("provider", s.config.Contract.Mappings.Self),
		zap.Int("passed", passed), zap.Int("failed", failed), zap.Int("missed", missed))
	if failed+missed > 0 {
		return fmt.Errorf("provider %q: %d passed, %d failed, %d missed, review the incompatible or missing contracts", s.config.Contract.Mappings.Self, passed, failed, missed)
	}
	return ctx.Err()
}

func bestMatch(mock contract, status string, tests []contract) (string, string) {
	best := -1
	var name, problem string
	for _, test := range tests {
		score, diff := schema.MatchProvider(mock.op, test.op, status)
		if diff == "" {
			return test.name, ""
		}
		if score > best {
			best, name, problem = score, test.name, diff
		}
	}
	return name, problem
}
