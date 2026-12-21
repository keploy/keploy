//go:build !windows

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	"go.uber.org/zap"
)

// TestReadIncomingParts_MultipartTempFileModeAndCleanupUnderZeroUmask verifies
// that incoming multipart file parts are written via os.CreateTemp with exact
// mode 0600 (never 0666 even under umask 0), use an unpredictable random
// keploy-multipart-*.bin name without embedding the client filename, and clean
// up the temporary file if reading the part fails mid-stream.
func TestReadIncomingParts_MultipartTempFileModeAndCleanupUnderZeroUmask(t *testing.T) {
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	// Control: confirm os.Create yields 0666 under umask 0.
	ctrlPath := filepath.Join(tmp, "control")
	cf, err := os.Create(ctrlPath)
	if err != nil {
		t.Fatalf("create control file: %v", err)
	}
	_ = cf.Close()
	if st, err := os.Lstat(ctrlPath); err != nil {
		t.Fatalf("lstat control: %v", err)
	} else if st.Mode().Perm() != 0o666 {
		t.Fatalf("control: os.Create under umask 0 gave %#o, want 0666", st.Mode().Perm())
	}
	_ = os.Remove(ctrlPath)

	writePart := func(mw *multipart.Writer, name string) (io.Writer, error) {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="`+name+`"`)
		return mw.CreatePart(h)
	}

	t.Run("private 0600 random temp file per upload", func(t *testing.T) {
		const (
			clientName = "confidential-payroll.bin"
			payload1   = "first upload bytes"
			payload2   = "second upload bytes"
		)
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for i, payload := range []string{payload1, payload2} {
			mp, err := writePart(mw, "metadata")
			if err != nil {
				t.Fatal(err)
			}
			tc := &models.TestCase{
				Name:          "upload",
				Kind:          models.HTTP,
				HasBinaryFile: true,
				HTTPReq: models.HTTPReq{
					Method: "POST",
					Form: []models.FormData{{
						Key:       "doc",
						FileNames: []string{clientName},
						Paths:     []string{"/agent/tmp/original.bin"},
					}},
				},
			}
			if i == 1 {
				tc.Name = "upload-2"
			}
			if err := json.NewEncoder(mp).Encode(tc); err != nil {
				t.Fatal(err)
			}
			fh := textproto.MIMEHeader{}
			fh.Set("Content-Disposition", `form-data; name="file"; filename="`+clientName+`"`)
			fp, err := mw.CreatePart(fh)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fp.Write([]byte(payload)); err != nil {
				t.Fatal(err)
			}
			if _, err := writePart(mw, "delimiter"); err != nil {
				t.Fatal(err)
			}
		}
		if err := mw.Close(); err != nil {
			t.Fatal(err)
		}

		client := &AgentClient{logger: zap.NewNop()}
		tcChan := make(chan *models.TestCase, 4)
		var ended atomic.Bool
		res := &http.Response{Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}
		client.readIncomingParts(context.Background(), res, mw.Boundary(), tcChan, &ended, &notRecordedSaid{})

		if len(tcChan) != 2 {
			t.Fatalf("received %d test cases, want 2", len(tcChan))
		}
		tc1 := <-tcChan
		tc2 := <-tcChan
		p1 := tc1.HTTPReq.Form[0].Paths[0]
		p2 := tc2.HTTPReq.Form[0].Paths[0]
		t.Cleanup(func() {
			_ = os.Remove(p1)
			_ = os.Remove(p2)
		})
		if p1 == p2 {
			t.Fatalf("two uploads with the same filename collided on %q", p1)
		}
		for idx, tc := range []struct {
			path    string
			payload string
		}{{p1, payload1}, {p2, payload2}} {
			if filepath.Dir(tc.path) != tmp {
				t.Fatalf("upload %d saved in %q, want %q", idx, filepath.Dir(tc.path), tmp)
			}
			base := filepath.Base(tc.path)
			if !strings.HasPrefix(base, "keploy-multipart-") || !strings.HasSuffix(base, ".bin") {
				t.Fatalf("upload %d temp name = %q, want keploy-multipart-*.bin", idx, base)
			}
			if strings.Contains(base, "confidential-payroll") {
				t.Fatalf("upload %d temp name %q embeds untrusted client filename", idx, base)
			}
			st, err := os.Lstat(tc.path)
			if err != nil {
				t.Fatalf("lstat upload %d: %v", idx, err)
			}
			if got := st.Mode().Perm(); got != 0o600 {
				t.Fatalf("upload %d temp file mode = %#o under umask 0, want 0600", idx, got)
			}
			got, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatalf("read upload %d: %v", idx, err)
			}
			if string(got) != tc.payload {
				t.Fatalf("upload %d content = %q, want %q", idx, got, tc.payload)
			}
		}
	})

	t.Run("truncated file stream removes temporary file", func(t *testing.T) {
		errTmp := t.TempDir()
		t.Setenv("TMPDIR", errTmp)

		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		mp, err := writePart(mw, "metadata")
		if err != nil {
			t.Fatal(err)
		}
		tc := &models.TestCase{
			Name:          "truncated",
			Kind:          models.HTTP,
			HasBinaryFile: true,
			HTTPReq: models.HTTPReq{
				Method: "POST",
				Form: []models.FormData{{
					Key:       "doc",
					FileNames: []string{"partial.bin"},
					Paths:     []string{"/agent/tmp/partial.bin"},
				}},
			},
		}
		if err := json.NewEncoder(mp).Encode(tc); err != nil {
			t.Fatal(err)
		}
		fh := textproto.MIMEHeader{}
		fh.Set("Content-Disposition", `form-data; name="file"; filename="partial.bin"`)
		fp, err := mw.CreatePart(fh)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fp.Write([]byte("truncated stream without closing boundary")); err != nil {
			t.Fatal(err)
		}
		// Intentionally do NOT call mw.Close() so io.Copy(outFile, part) fails
		// with io.ErrUnexpectedEOF.

		client := &AgentClient{logger: zap.NewNop()}
		tcChan := make(chan *models.TestCase, 2)
		var ended atomic.Bool
		res := &http.Response{Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}
		client.readIncomingParts(context.Background(), res, mw.Boundary(), tcChan, &ended, &notRecordedSaid{})

		if len(tcChan) != 0 {
			t.Fatalf("expected 0 test cases on truncated stream, got %d", len(tcChan))
		}
		entries, err := os.ReadDir(errTmp)
		if err != nil {
			t.Fatalf("readdir errTmp: %v", err)
		}
		if len(entries) != 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("failed multipart stream leaked temporary files: %v", names)
		}
	})
}
