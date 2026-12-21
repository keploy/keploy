package reportdb

import (
	"bytes"
	"context"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/yaml"
)

// A report whose results' bodies a replay kept in a spill file
// (models.TestResult.Bodies) is written byte for byte as the same report
// with every result whole, in each format; the results the caller holds get
// no body back.
func TestWriteReportStreamSpilledBodiesByteIdentical(t *testing.T) {
	for _, format := range []yaml.Format{yaml.FormatYAML, yaml.FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			whole := buildSyntheticReport(5, 2048)
			whole.Tests[1].GrpcReq = models.GrpcReq{Body: models.GrpcLengthPrefixedMessage{DecodedData: "grpc-req"}}
			whole.Tests[2].Req.Body = ""
			spill, err := models.NewResultBodySpill(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = spill.Close() }()
			spilled := *whole
			spilled.Tests = make([]models.TestResult, len(whole.Tests))
			for i := range whole.Tests {
				if spilled.Tests[i], err = spill.Take(&whole.Tests[i]); err != nil {
					t.Fatal(err)
				}
			}
			var want, got bytes.Buffer
			if err := writeReportStream(context.Background(), &want, format, whole); err != nil {
				t.Fatal(err)
			}
			if err := writeReportStream(context.Background(), &got, format, &spilled); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Fatalf("the report of spilled results (%d bytes) is not the report of whole ones (%d bytes)", got.Len(), want.Len())
			}
			for i, r := range spilled.Tests {
				if r.Res.Body != "" || r.Bodies == nil {
					t.Errorf("result %d got its bodies back in the caller's report", i)
				}
			}
		})
	}
}
