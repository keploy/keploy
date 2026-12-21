// Package util provides utility functions for the integration package.
package util

import (
	"encoding/base64"
	"unicode"

	"go.keploy.io/server/v3/pkg/models"
)

func IsASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func DecodeBase64(encoded string) ([]byte, error) {
	// Decode the base64 encoded string to buffer
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func EncodeBase64(decoded []byte) string {
	// Encode the []byte string to encoded string
	return base64.StdEncoding.EncodeToString(decoded)
}

// CreateShingles and legacy Jaccard fuzzy matching were deleted along with
// generic/HTTP fuzzy matchers.

func GetMockByKind(mocks []*models.Mock, kind string) []*models.Mock {
	var filteredMocks []*models.Mock
	for _, mock := range mocks {
		if mock.Kind == models.Kind(kind) {
			filteredMocks = append(filteredMocks, mock)
		}
	}
	return filteredMocks
}

// scram enum values
const (
	SCRAM_SHA_1   = "SCRAM-SHA-1"
	SCRAM_SHA_256 = "SCRAM-SHA-256"
)
