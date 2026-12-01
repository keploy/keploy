package models

import (
	"errors"
	"fmt"
)

// CaptureWarningMalformedMock is the warning code emitted when a malformed mock
// (for example, an HTTP mock missing its request or response payload) is
// refused rather than persisted or dereferenced.
const CaptureWarningMalformedMock = "malformed_mock"

// ErrMockMalformed marks a mock whose kind-specific spec payload is missing or
// structurally incomplete (such as an HTTP mock with nil Spec.HTTPReq). Callers
// at the persistence boundary wrap this alongside ErrMockEncode so the recorder
// refuses the mock with a counted capture warning instead of panicking.
var ErrMockMalformed = errors.New("malformed mock spec")

// ValidateSpec reports whether m carries the kind-specific payload pointers
// required to encode and persist it safely. Control frames (RevokedTests,
// StreamEndKind) are not persisted mocks and should be handled before calling
// ValidateSpec.
func (m *Mock) ValidateSpec() error {
	if m == nil {
		return fmt.Errorf("%w: mock is nil", ErrMockMalformed)
	}
	switch m.Kind {
	case HTTP, HTTPFault:
		if m.Spec.HTTPReq == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTPReq", ErrMockMalformed, m.Kind, m.Name)
		}
		if m.Spec.HTTPResp == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTPResp", ErrMockMalformed, m.Kind, m.Name)
		}
	case GRPC_EXPORT, GRPCFault:
		if m.Spec.GRPCReq == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.GRPCReq", ErrMockMalformed, m.Kind, m.Name)
		}
		if m.Spec.GRPCResp == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.GRPCResp", ErrMockMalformed, m.Kind, m.Name)
		}
	case HTTP2:
		if m.Spec.HTTP2Req == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Req", ErrMockMalformed, m.Kind, m.Name)
		}
		if m.Spec.HTTP2Resp == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Resp", ErrMockMalformed, m.Kind, m.Name)
		}
	}
	return nil
}
