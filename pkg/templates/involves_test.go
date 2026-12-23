package templates

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

func TestRun_InvolvesTestCase(t *testing.T) {
	run := NewRun(zap.NewNop(), map[string]interface{}{"id": "42"}, nil)
	emptyRun := NewRun(zap.NewNop(), nil, nil)

	httpWithBody := &models.TestCase{
		Kind:     models.HTTP,
		HTTPResp: models.HTTPResp{Body: `{"id":"{{string .id}}"}`},
	}
	if (*Run)(nil).InvolvesTestCase(httpWithBody) {
		t.Fatal("nil Run must return false")
	}
	if emptyRun.InvolvesTestCase(httpWithBody) {
		t.Fatal("empty Run must return false")
	}
	if run.InvolvesTestCase(nil) {
		t.Fatal("nil TestCase must return false")
	}

	secretOnlyRun := NewRun(zap.NewNop(), nil, map[string]interface{}{"tok": "s3cr3t"})
	if !secretOnlyRun.InvolvesTestCase(&models.TestCase{
		Kind:     models.HTTP,
		HTTPResp: models.HTTPResp{Body: `{"token":"{{string .secret.tok}}"}`},
	}) {
		t.Fatal("secret-only Run must return true for response holding a secret placeholder")
	}

	cases := []struct {
		name string
		tc   *models.TestCase
		want bool
	}{
		{
			name: "http plain body and headers",
			tc: &models.TestCase{
				Kind: models.HTTP,
				HTTPResp: models.HTTPResp{
					Header: map[string]string{"Content-Type": "application/json"},
					Body:   `{"ok":true}`,
				},
			},
			want: false,
		},
		{
			name: "http body placeholder",
			tc:   httpWithBody,
			want: true,
		},
		{
			name: "http header value placeholder",
			tc: &models.TestCase{
				Kind: models.HTTP,
				HTTPResp: models.HTTPResp{
					Header: map[string]string{"X-Req-Id": "{{string .id}}"},
					Body:   `{"ok":true}`,
				},
			},
			want: true,
		},
		{
			name: "http stream body chunk placeholder",
			tc: &models.TestCase{
				Kind: models.HTTP,
				HTTPResp: models.HTTPResp{
					StreamBody: []models.HTTPStreamChunk{
						{Data: []models.HTTPStreamDataField{{Key: "data", Value: `{"id":"{{string .id}}"}`}}},
					},
				},
			},
			want: true,
		},
		{
			name: "http header key placeholder",
			tc: &models.TestCase{
				Kind: models.HTTP,
				HTTPResp: models.HTTPResp{
					Header: map[string]string{"X-{{string .id}}": "val"},
					Body:   `{"ok":true}`,
				},
			},
			want: true,
		},
		{
			name: "grpc plain stream",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Headers: models.GrpcHeaders{
						PseudoHeaders:   map[string]string{":status": "200"},
						OrdinaryHeaders: map[string]string{"content-type": "application/grpc"},
					},
					Body: models.GrpcLengthPrefixedMessage{DecodedData: `1: {"a"}`},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{DecodedData: `1: {"b"}`},
					},
					Trailers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"grpc-status": "0"},
					},
				},
			},
			want: false,
		},
		{
			name: "grpc no-messages plain",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					NoMessages: true,
					Trailers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"grpc-status": "0"},
					},
				},
			},
			want: false,
		},
		{
			name: "grpc body message 0 placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Body: models.GrpcLengthPrefixedMessage{DecodedData: `1: {"{{string .id}}"}`},
				},
			},
			want: true,
		},
		{
			name: "grpc additional message placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Body: models.GrpcLengthPrefixedMessage{DecodedData: `1: {"ok"}`},
					AdditionalMessages: []models.GrpcLengthPrefixedMessage{
						{DecodedData: `1: {"{{string .id}}"}`},
					},
				},
			},
			want: true,
		},
		{
			name: "grpc header ordinary value placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Headers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"x-id": "{{string .id}}"},
					},
				},
			},
			want: true,
		},
		{
			name: "grpc header pseudo value placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Headers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{":custom": "{{string .id}}"},
					},
				},
			},
			want: true,
		},
		{
			name: "grpc trailer ordinary value placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Trailers: models.GrpcHeaders{
						OrdinaryHeaders: map[string]string{"x-trail": "{{string .id}}"},
					},
				},
			},
			want: true,
		},
		{
			name: "grpc trailer key placeholder",
			tc: &models.TestCase{
				Kind: models.GRPC_EXPORT,
				GrpcResp: models.GrpcResp{
					Trailers: models.GrpcHeaders{
						PseudoHeaders: map[string]string{"x-{{string .id}}": "1"},
					},
				},
			},
			want: true,
		},
		{
			name: "unknown kind",
			tc: &models.TestCase{
				Kind:     models.Kind("OTHER"),
				HTTPResp: models.HTTPResp{Body: "{{string .id}}"},
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := run.InvolvesTestCase(tc.tc); got != tc.want {
				t.Fatalf("InvolvesTestCase = %v, want %v", got, tc.want)
			}
		})
	}
}
