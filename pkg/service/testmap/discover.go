package testmap

import (
	"os"

	"gopkg.in/yaml.v3"
)

// RouteDiscoverer maps application routes to source files.
type RouteDiscoverer interface {
	Discover(root string) (EndpointMap, error)
}

// NoopDiscoverer is the default discoverer until framework adapters are added.
type NoopDiscoverer struct{}

// Discover returns an empty route map.
func (NoopDiscoverer) Discover(string) (EndpointMap, error) {
	return EndpointMap{}, nil
}

// ManifestDiscoverer reads a user-supplied route manifest.
type ManifestDiscoverer struct {
	File string
}

// Discover reads route mappings from the configured YAML file.
func (d ManifestDiscoverer) Discover(string) (EndpointMap, error) {
	if d.File == "" {
		return EndpointMap{}, nil
	}
	b, err := os.ReadFile(d.File)
	if os.IsNotExist(err) {
		return EndpointMap{}, nil
	}
	if err != nil {
		return nil, err
	}
	var endpoints EndpointMap
	if err := yaml.Unmarshal(b, &endpoints); err != nil {
		return nil, err
	}
	if endpoints == nil {
		endpoints = EndpointMap{}
	}
	return endpoints, nil
}
