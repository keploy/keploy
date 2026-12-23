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

// ErrMockInvalidKind marks a mock whose Kind is unknown or cannot be encoded
// directly (for example, an unrecognized kind or a disk-only fault kind such as
// HttpFault passed directly to the encoder). Callers at HTTP/API boundaries can
// match this sentinel via errors.Is to answer 400 Bad Request.
var ErrMockInvalidKind = errors.New("type of mock is invalid")

// ErrFaultInvalid marks a mock whose Spec.Fault violates the fault schema rules
// (for example, open_at_stop on a reset fault, missing fault kind, or HTTP-only
// fault fields on a gRPC mock). Distinct from ErrFaultUnsupported (an unknown
// fault kind or an unsupported protocol) and ErrMockMalformed (missing required
// spec payload pointers). Callers at HTTP/API boundaries can match both
// ErrFaultInvalid and ErrFaultUnsupported via errors.Is to answer 400.
var ErrFaultInvalid = errors.New("invalid fault")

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
	case HTTP2, HTTP2Fault:
		if m.Spec.HTTP2Req == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Req", ErrMockMalformed, m.Kind, m.Name)
		}
		if m.Spec.HTTP2Resp == nil {
			return fmt.Errorf("%w: %s mock %q has nil Spec.HTTP2Resp", ErrMockMalformed, m.Kind, m.Name)
		}
	}
	return nil
}

// ValidateFaultForEncode checks m.Spec.Fault before encoding or persisting m.
//
// Unlike ValidateFault (used at replay load time, which also requires a
// registered fault enactor for gRPC and HTTP/2), ValidateFaultForEncode
// validates HTTP, HTTP/2, and gRPC faults on their schema rules without
// requiring replay-time enactors so callers that only persist mocks (such as
// k8s-proxy and api-server) still accept valid HTTP/2 and gRPC fault mocks
// while refusing unknown or invalid faults (for example, fault.kind "bogus",
// open_at_stop on a reset, or non-open_at_stop HTTP/2 faults).
//
// All other kinds (non-fault protocols such as Mongo/MySQL, and disk-only
// *Fault kinds) delegate to ValidateFault. Every non-nil error returned wraps
// either ErrFaultUnsupported or ErrFaultInvalid.
func (m *Mock) ValidateFaultForEncode() error {
	if m == nil || m.Spec.Fault == nil {
		return nil
	}
	var err error
	switch m.Kind {
	case HTTP:
		if m.Spec.Fault.Messages != 0 {
			err = fmt.Errorf("mock %q: fault messages on an HTTP call: an HTTP answer is counted in bytes; write body_bytes", m.Name)
		} else if verr := m.Spec.Fault.Validate(); verr != nil {
			err = fmt.Errorf("mock %q: %w", m.Name, verr)
		}
	case HTTP2:
		err = m.validateHTTP2Fault(false)
	case GRPC_EXPORT:
		if gerr := m.validateGRPCFault(); gerr != nil {
			err = fmt.Errorf("mock %q: %w", m.Name, gerr)
		} else if verr := m.Spec.Fault.Validate(); verr != nil {
			err = fmt.Errorf("mock %q: %w", m.Name, verr)
		}
	default:
		err = m.ValidateFault()
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrFaultUnsupported) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrFaultInvalid, err)
}
