package tools

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// When a gRPC decoded_data scalar holds two detected secrets of the same rule
// and length, redaction must assign their placeholder names in a stable order.
// Go's random map iteration otherwise swaps which token gets the base name and
// which gets the _2 suffix between runs of keploy sanitize.
func TestRedactYAMLGrpcDecodedDataPlaceholderOrderIsStable(t *testing.T) {
	// Split the literals so secret scanners do not read this source as a live credential.
	firstKey := "sk_" + "live_51H8xYzAbCdEfGhIjKlMnOpQrStUvWx"
	secondKey := "sk_" + "live_51H8xYzAbCdEfGhIjKlMnOpQrStUvWy"
	src := []byte("version: api.keploy.io/v1beta1\nkind: Grpc\nname: test-1\nspec:\n  req:\n    decoded_data: \"" +
		firstKey + " " + secondKey + "\"\n")

	wantLine := `decoded_data: "{{string .secret.Test1_StripeAccessToken }} {{string .secret.Test1_StripeAccessToken_2 }}"`
	for run := 0; run < 30; run++ {
		secrets := map[string]string{}
		out, err := RedactYAML(src, secrets, "test-1")
		require.NoError(t, err)
		require.Len(t, secrets, 2, "run %d: both secrets should be redacted", run)

		var got string
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "decoded_data:") {
				got = strings.TrimSpace(line)
			}
		}
		require.Equal(t, wantLine, got, "run %d: placeholder order changed", run)
		require.Equal(t, firstKey, secrets["Test1_StripeAccessToken"])
		require.Equal(t, secondKey, secrets["Test1_StripeAccessToken_2"])
	}
}

// Two secrets of different rule families inside one expanded token must also
// pick their placeholder's base name in a stable order.
func TestRedactYAMLGrpcDecodedDataBaseNameOrderIsStable(t *testing.T) {
	awsKey := "AKIA" + "IAI44S9F4G8EXAMPLE"
	stripeKey := "sk_" + "live_51H8xYzAbCdEfGhIjKlMnOpQrStUvWx"
	src := []byte("version: api.keploy.io/v1beta1\nkind: Grpc\nname: test-1\nspec:\n  req:\n    decoded_data: \"https://x.test/?aws=" +
		awsKey + "&key=" + stripeKey + "\"\n")

	wantLine := `decoded_data: "{{string .secret.Test1_AwsAccessKey }}"`
	for run := 0; run < 30; run++ {
		secrets := map[string]string{}
		out, err := RedactYAML(src, secrets, "test-1")
		require.NoError(t, err)
		require.Len(t, secrets, 1, "run %d: both secrets should expand into one redacted token", run)

		var got string
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "decoded_data:") {
				got = strings.TrimSpace(line)
			}
		}
		require.Equal(t, wantLine, got, "run %d: placeholder base name changed", run)
		require.Equal(t, "https://x.test/?aws="+awsKey+"&key="+stripeKey, secrets["Test1_AwsAccessKey"])
	}
}
