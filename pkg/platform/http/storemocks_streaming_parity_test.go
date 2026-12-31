package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/models/mysql"
)

func makeParityEncToken(tag string, idx int) string {
	raw := []byte(fmt.Sprintf("nonce12bytes_secret_%s_%04d_gcmtag16bytes", tag, idx))
	return "ENC:string:keyA:" + base64.RawURLEncoding.EncodeToString(raw)
}

type parityStreamSource struct {
	docs        map[string]*models.Mock
	rawDocs     map[string][]byte
	mut         models.PayloadMutator
	batchMut    models.BatchPayloadMutator
	batchPref   models.PayloadBatchPrefetcher
	rawScanHits atomic.Int64
	decodeHits  atomic.Int64
}

func (s *parityStreamSource) LoadPayload(_ context.Context, at models.PayloadAt) (*models.Mock, error) {
	s.decodeHits.Add(1)
	m := s.docs[at.Name]
	if m == nil {
		return nil, fmt.Errorf("missing mock %q", at.Name)
	}
	return m.ShallowCopy(), nil
}

func (s *parityStreamSource) LoadPayloadBatch(_ context.Context, ats []models.PayloadAt) ([]*models.Mock, error) {
	out := make([]*models.Mock, len(ats))
	for i, at := range ats {
		s.decodeHits.Add(1)
		m := s.docs[at.Name]
		if m == nil {
			return nil, fmt.Errorf("missing mock %q", at.Name)
		}
		out[i] = m.ShallowCopy()
	}
	return out, nil
}

func (s *parityStreamSource) StreamPayloads(_ context.Context, ats []models.PayloadAt, maxChunkBytes int, yield func(startIdx int, loaded []*models.Mock) error) error {
	if maxChunkBytes <= 0 {
		var single [1]*models.Mock
		for i, at := range ats {
			s.decodeHits.Add(1)
			m := s.docs[at.Name]
			if m == nil {
				return fmt.Errorf("missing mock %q", at.Name)
			}
			single[0] = m.ShallowCopy()
			if err := yield(i, single[:]); err != nil {
				return err
			}
			single[0] = nil
		}
		return nil
	}
	for pos := 0; pos < len(ats); {
		end := pos + 1
		sz := ats[pos].Length
		for end < len(ats) && sz+ats[end].Length <= maxChunkBytes {
			sz += ats[end].Length
			end++
		}
		buf := make([]*models.Mock, end-pos)
		for j := 0; j < len(buf); j++ {
			s.decodeHits.Add(1)
			m := s.docs[ats[pos+j].Name]
			if m == nil {
				return fmt.Errorf("missing mock %q", ats[pos+j].Name)
			}
			buf[j] = m.ShallowCopy()
		}
		if err := yield(pos, buf); err != nil {
			return err
		}
		pos = end
	}
	return nil
}

func (s *parityStreamSource) StreamRawPayloads(_ context.Context, ats []models.PayloadAt, yield func(idx int, raw []byte, decode func() (*models.Mock, error)) error) error {
	for i, at := range ats {
		s.rawScanHits.Add(1)
		raw := s.rawDocs[at.Name]
		name := at.Name
		if err := yield(i, raw, func() (*models.Mock, error) {
			s.decodeHits.Add(1)
			m := s.docs[name]
			if m == nil {
				return nil, fmt.Errorf("missing mock %q", name)
			}
			return m.ShallowCopy(), nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *parityStreamSource) SetPayloadMutator(m models.PayloadMutator) { s.mut = m }
func (s *parityStreamSource) PayloadMutator() models.PayloadMutator     { return s.mut }
func (s *parityStreamSource) SetBatchPayloadMutator(m models.BatchPayloadMutator) {
	s.batchMut = m
}
func (s *parityStreamSource) BatchPayloadMutator() models.BatchPayloadMutator { return s.batchMut }
func (s *parityStreamSource) SetBatchPayloadPrefetcher(p models.PayloadBatchPrefetcher) {
	s.batchPref = p
}
func (s *parityStreamSource) BatchPayloadPrefetcher() models.PayloadBatchPrefetcher {
	return s.batchPref
}

func buildMixedParityMocks(t *testing.T, encrypted bool) ([]*models.Mock, map[string][]byte) {
	t.Helper()
	base := time.Unix(1700000000, 0).UTC()
	var fulls []*models.Mock
	raws := make(map[string][]byte)

	for i := 0; i < 18; i++ {
		name := fmt.Sprintf("parity-mock-%03d", i)
		var m *models.Mock
		switch i % 3 {
		case 0:
			tok := fmt.Sprintf("plain-val-%d", i)
			urlStr := fmt.Sprintf("http://svc.local/api/%d", i)
			if encrypted {
				tok = makeParityEncToken("tok", i)
				segTok := makeParityEncToken("seg", i)
				qTok := makeParityEncToken("qry", i)
				urlStr = fmt.Sprintf("http://svc.local/v1/sessions/%s/orders?token=%s", segTok, url.QueryEscape(qTok))
			}
			bodyObj := map[string]string{
				"secret": tok,
				"pad":    strings.Repeat("x", 6000),
			}
			bodyBytes, _ := json.Marshal(bodyObj)
			hdrVal := "Bearer plain"
			if encrypted {
				hdrVal = makeParityEncToken("hdr", i)
			}
			m = &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.HTTP,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
					HTTPReq: &models.HTTPReq{
						Method: "POST",
						URL:    urlStr,
						Header: map[string]string{"Authorization": hdrVal},
						Body:   string(bodyBytes),
					},
					HTTPResp: &models.HTTPResp{
						StatusCode: 200,
						Header:     map[string]string{"Content-Type": "application/json"},
						Body:       string(bodyBytes),
					},
				},
			}
			raws[name] = []byte(urlStr + " " + hdrVal + " " + string(bodyBytes))
		case 1:
			sec := fmt.Sprintf(`{"find":"items","filter":{"id":%d},"pad":"%s"}`, i, strings.Repeat("m", 5000))
			if encrypted {
				sec = fmt.Sprintf(`{"find":"items","filter":{"token":"%s"},"pad":"%s"}`, makeParityEncToken("mgo", i), strings.Repeat("m", 5000))
			}
			m = &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.Mongo,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
					MongoRequests: []models.MongoRequest{
						{Message: &models.MongoOpMessage{Sections: []string{sec}}},
					},
					MongoResponses: []models.MongoResponse{
						{Message: &models.MongoOpMessage{Sections: []string{`{"ok":1}`}}},
					},
				},
			}
			raws[name] = []byte(sec)
		default:
			q := fmt.Sprintf("SELECT %d, '%s'", i, strings.Repeat("s", 1024))
			if encrypted {
				q = fmt.Sprintf("SELECT '%s', '%s'", makeParityEncToken("sql", i), strings.Repeat("s", 1024))
			}
			m = &models.Mock{
				Version: models.GetVersion(),
				Name:    name,
				Kind:    models.MySQL,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
					ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
					MySQLRequests: []mysql.Request{
						{Message: &mysql.QueryPacket{Query: q}},
					},
					MySQLResponses: []mysql.Response{
						{Payload: "ok"},
					},
				},
			}
			raws[name] = []byte(q)
		}
		fulls = append(fulls, m)
	}
	return fulls, raws
}

func TestEncodeStoreMocksBatchStreamingByteEqualToLegacy(t *testing.T) {
	ctx := context.Background()

	type modeCase struct {
		name      string
		encrypted bool
		prefetch  bool
	}
	modes := []modeCase{
		{name: "plain_no_mutator", encrypted: false, prefetch: false},
		{name: "plain_with_prefetcher", encrypted: false, prefetch: true},
		{name: "encrypted_whole_batch_prefetcher", encrypted: true, prefetch: true},
	}
	encodings := []string{"", models.MockStreamEncodingZstd}

	for _, mc := range modes {
		for _, enc := range encodings {
			encLabel := "gob"
			if enc != "" {
				encLabel = enc
			}
			t.Run(mc.name+"/"+encLabel, func(t *testing.T) {
				// Build two independent disk-backed stub slices: one for legacy
				// WithPayloads + encodeStoreMocksBatch, one for streaming.
				makeStubs := func() (*parityStreamSource, []*models.Mock) {
					fulls, raws := buildMixedParityMocks(t, mc.encrypted)
					src := &parityStreamSource{
						docs:    make(map[string]*models.Mock, len(fulls)),
						rawDocs: raws,
					}
					if mc.prefetch {
						var mu sync.Mutex
						prefetched := make(map[string]string)
						collect := func(m *models.Mock) {
							if m.Spec.HTTPReq != nil {
								for _, v := range m.Spec.HTTPReq.Header {
									if strings.HasPrefix(v, "ENC:") {
										prefetched[v] = "DEC(" + v + ")"
									}
								}
								if u, err := models.ParseRequestURL(m.Spec.HTTPReq.URL); err == nil {
									for _, seg := range strings.Split(u.Path, "/") {
										if strings.HasPrefix(seg, "ENC:") {
											prefetched[seg] = "DEC(" + seg + ")"
										}
									}
									for _, vals := range u.Query() {
										for _, v := range vals {
											if strings.HasPrefix(v, "ENC:") {
												prefetched[v] = "DEC(" + v + ")"
											}
										}
									}
								}
								if strings.Contains(m.Spec.HTTPReq.Body, "ENC:") {
									var arr []string
									if err := json.Unmarshal([]byte(m.Spec.HTTPReq.Body), &arr); err == nil {
										for _, s := range arr {
											if strings.HasPrefix(s, "ENC:") {
												prefetched[s] = "DEC(" + s + ")"
											}
										}
									} else {
										var obj map[string]string
										if err := json.Unmarshal([]byte(m.Spec.HTTPReq.Body), &obj); err == nil {
											for _, s := range obj {
												if strings.HasPrefix(s, "ENC:") {
													prefetched[s] = "DEC(" + s + ")"
												}
											}
										}
									}
								}
							}
							for _, rq := range m.Spec.MongoRequests {
								if op, ok := rq.Message.(*models.MongoOpMessage); ok && op != nil {
									for _, sec := range op.Sections {
										if idx := strings.Index(sec, "ENC:"); idx >= 0 {
											end := strings.Index(sec[idx:], `"`)
											if end > 0 {
												tok := sec[idx : idx+end]
												prefetched[tok] = "DEC(" + tok + ")"
											}
										}
									}
								}
							}
							for _, rq := range m.Spec.MySQLRequests {
								if qp, ok := rq.Message.(*mysql.QueryPacket); ok && qp != nil {
									if idx := strings.Index(qp.Query, "ENC:"); idx >= 0 {
										end := strings.Index(qp.Query[idx:], `'`)
										if end > 0 {
											tok := qp.Query[idx : idx+end]
											prefetched[tok] = "DEC(" + tok + ")"
										}
									}
								}
							}
						}
						mutateOne := func(_ context.Context, m *models.Mock) error {
							mu.Lock()
							defer mu.Unlock()
							if m.Spec.HTTPReq != nil {
								hdr := make(map[string]string, len(m.Spec.HTTPReq.Header))
								for k, v := range m.Spec.HTTPReq.Header {
									if dec, ok := prefetched[v]; ok {
										hdr[k] = dec
									} else {
										hdr[k] = v
									}
								}
								m.Spec.HTTPReq.Header = hdr
								for tok, dec := range prefetched {
									m.Spec.HTTPReq.URL = strings.ReplaceAll(m.Spec.HTTPReq.URL, tok, dec)
									m.Spec.HTTPReq.URL = strings.ReplaceAll(m.Spec.HTTPReq.URL, url.QueryEscape(tok), url.QueryEscape(dec))
									m.Spec.HTTPReq.Body = strings.ReplaceAll(m.Spec.HTTPReq.Body, tok, dec)
								}
							}
							if m.Spec.HTTPResp != nil {
								for tok, dec := range prefetched {
									m.Spec.HTTPResp.Body = strings.ReplaceAll(m.Spec.HTTPResp.Body, tok, dec)
								}
							}
							for i := range m.Spec.MongoRequests {
								if op, ok := m.Spec.MongoRequests[i].Message.(*models.MongoOpMessage); ok && op != nil {
									secs := make([]string, len(op.Sections))
									for j, s := range op.Sections {
										for tok, dec := range prefetched {
											s = strings.ReplaceAll(s, tok, dec)
										}
										secs[j] = s
									}
									m.Spec.MongoRequests[i].Message = &models.MongoOpMessage{Sections: secs}
								}
							}
							for i := range m.Spec.MySQLRequests {
								if qp, ok := m.Spec.MySQLRequests[i].Message.(*mysql.QueryPacket); ok && qp != nil {
									q := qp.Query
									for tok, dec := range prefetched {
										q = strings.ReplaceAll(q, tok, dec)
									}
									m.Spec.MySQLRequests[i].Message = &mysql.QueryPacket{Query: q}
								}
							}
							return nil
						}
						prefetchFn := func(_ context.Context, ms []*models.Mock) error {
							mu.Lock()
							for _, m := range ms {
								collect(m)
							}
							mu.Unlock()
							return nil
						}
						src.SetPayloadMutator(mutateOne)
						src.SetBatchPayloadPrefetcher(prefetchFn)
						src.SetBatchPayloadMutator(func(ctx context.Context, ms []*models.Mock) error {
							if err := prefetchFn(ctx, ms); err != nil {
								return err
							}
							for _, m := range ms {
								if err := models.MutatePayload(ctx, m, mutateOne); err != nil {
									return err
								}
							}
							return nil
						})
					}
					stubs := make([]*models.Mock, len(fulls))
					off := int64(0)
					for i, f := range fulls {
						src.docs[f.Name] = f
						stub := f.ShallowCopy()
						sz := len(raws[f.Name])
						stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: off, Length: sz, Name: f.Name})
						off += int64(sz)
						stubs[i] = stub
					}
					return src, stubs
				}

				_, legacyStubs := makeStubs()
				hydrated, _, err := models.WithPayloads(ctx, legacyStubs)
				if err != nil {
					t.Fatalf("legacy WithPayloads: %v", err)
				}
				zwLegacy, err := newStoreMocksBatchZstdWriter()
				if err != nil {
					t.Fatalf("newStoreMocksBatchZstdWriter: %v", err)
				}
				defer func() { _ = zwLegacy.Close() }()
				wantWire, wantRaw, err := encodeStoreMocksBatch(7, hydrated, enc, zwLegacy)
				if err != nil {
					t.Fatalf("encodeStoreMocksBatch: %v", err)
				}

				_, streamStubs := makeStubs()
				zwStream, err := newStoreMocksBatchZstdWriter()
				if err != nil {
					t.Fatalf("newStoreMocksBatchZstdWriter: %v", err)
				}
				defer func() { _ = zwStream.Close() }()
				gotWire, gotRaw, gotRB, err := encodeStoreMocksBatchStreaming(ctx, 7, streamStubs, enc, zwStream)
				if err != nil {
					t.Fatalf("encodeStoreMocksBatchStreaming: %v", err)
				}

				if gotRB != int64(len(streamStubs)) {
					t.Fatalf("readBack = %d, want %d", gotRB, len(streamStubs))
				}
				if gotRaw != wantRaw {
					t.Fatalf("rawBytes = %d, want %d", gotRaw, wantRaw)
				}
				if !bytes.Equal(gotWire, wantWire) {
					t.Fatalf("wire bytes differ: streaming len=%d vs legacy len=%d", len(gotWire), len(wantWire))
				}
			})
		}
	}
}

func TestWholeBatchPrefetchCallsOncePerWireBatchOn100KBEncryptedMocks(t *testing.T) {
	ctx := context.Background()
	const (
		numMocks = 70
		padBytes = 100 << 10 // ~100 KiB per mock => ~7 MiB single wire batch
	)
	pad := strings.Repeat("p", padBytes)
	base := time.Unix(1700000000, 0).UTC()

	src := &parityStreamSource{
		docs:    make(map[string]*models.Mock, numMocks),
		rawDocs: make(map[string][]byte, numMocks),
	}
	var prefetchCalls atomic.Int64
	var prefetchTotalBodyBytes atomic.Int64
	var tokensSeen atomic.Int64
	prefetched := make(map[string]string, numMocks)
	var mu sync.Mutex

	src.SetBatchPayloadPrefetcher(func(_ context.Context, ms []*models.Mock) error {
		prefetchCalls.Add(1)
		mu.Lock()
		defer mu.Unlock()
		for _, m := range ms {
			if m.Spec.HTTPReq != nil {
				for _, tok := range m.Spec.HTTPReq.Header {
					if strings.HasPrefix(tok, "ENC:") {
						prefetched[tok] = "OPEN_" + tok
						tokensSeen.Add(1)
					}
				}
			}
			if m.Spec.HTTPResp != nil {
				prefetchTotalBodyBytes.Add(int64(len(m.Spec.HTTPResp.Body)))
			}
		}
		return nil
	})
	src.SetPayloadMutator(func(_ context.Context, m *models.Mock) error {
		if m.Spec.HTTPResp != nil {
			mu.Lock()
			for tok, plain := range prefetched {
				if strings.Contains(m.Spec.HTTPResp.Body, tok) {
					m.Spec.HTTPResp.Body = strings.ReplaceAll(m.Spec.HTTPResp.Body, tok, plain)
				}
			}
			mu.Unlock()
		}
		return nil
	})

	stubs := make([]*models.Mock, numMocks)
	off := int64(0)
	for i := 0; i < numMocks; i++ {
		name := fmt.Sprintf("enc-100kb-%03d", i)
		tok := makeParityEncToken("bulk", i)
		bodyBytes, _ := json.Marshal(map[string]string{"secret": tok, "bulk": pad})
		full := &models.Mock{
			Version: models.GetVersion(),
			Name:    name,
			Kind:    models.HTTP,
			Spec: models.MockSpec{
				Metadata:         map[string]string{"type": "mocks"},
				ReqTimestampMock: base.Add(time.Duration(i) * time.Millisecond),
				ResTimestampMock: base.Add(time.Duration(i)*time.Millisecond + time.Microsecond),
				HTTPReq:          &models.HTTPReq{Method: "GET", URL: fmt.Sprintf("http://svc.local/%d", i)},
				HTTPResp:         &models.HTTPResp{StatusCode: 200, Body: string(bodyBytes)},
			},
		}
		src.docs[name] = full
		src.rawDocs[name] = bodyBytes
		stub := full.ShallowCopy()
		stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: off, Length: len(bodyBytes), Name: name})
		off += int64(len(bodyBytes))
		stubs[i] = stub
	}

	zw, err := newStoreMocksBatchZstdWriter()
	if err != nil {
		t.Fatalf("newStoreMocksBatchZstdWriter: %v", err)
	}
	defer func() { _ = zw.Close() }()

	if _, _, rb, err := encodeStoreMocksBatchStreaming(ctx, 1, stubs, models.MockStreamEncodingZstd, zw); err != nil {
		t.Fatalf("encodeStoreMocksBatchStreaming: %v", err)
	} else if rb != numMocks {
		t.Fatalf("readBack = %d, want %d", rb, numMocks)
	}

	if got := prefetchCalls.Load(); got != 1 {
		t.Fatalf("PrefetchMocks called %d times for one 7 MiB wire batch, want 1 (whole-batch prefetch)", got)
	}
	if got := tokensSeen.Load(); got != numMocks {
		t.Fatalf("PrefetchMocks saw %d tokens, want %d", got, numMocks)
	}
	if got := prefetchTotalBodyBytes.Load(); got > 0 {
		t.Fatalf("prefetch carrier bodies totaled %d bytes across %d x 100 KiB mocks, want 0 (raw token scan must not retain bodies)", got, numMocks)
	}
	if got := src.decodeHits.Load(); got != numMocks {
		t.Fatalf("YAML/mock decodes = %d, want %d (single decode pass only; Pass 1 must scan raw bytes)", got, numMocks)
	}
}

func TestWholeBatchPrefetchDecodesBase64BinaryKinds(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1700000000, 0).UTC()
	for _, tc := range []struct {
		name string
		kind models.Kind
		pad  string
	}{
		{name: "redis_b64_align0", kind: models.REDIS, pad: ""},
		{name: "pulsar_b64_align1", kind: models.Kind("Pulsar"), pad: "x"},
		{name: "kafka_b64_align2", kind: models.KAFKA, pad: "xy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tok := makeParityEncToken("bin", 1)
			b64 := base64.StdEncoding.EncodeToString([]byte(tc.pad + tok))
			full := &models.Mock{
				Version: models.GetVersion(),
				Name:    tc.name,
				Kind:    tc.kind,
				Spec: models.MockSpec{
					Metadata:         map[string]string{"type": "mocks"},
					ReqTimestampMock: base,
					ResTimestampMock: base.Add(time.Microsecond),
					GenericRequests: []models.Payload{
						{Message: []models.OutputBinary{{Type: "base64", Data: b64}}},
					},
				},
			}
			src := &parityStreamSource{
				docs:    map[string]*models.Mock{tc.name: full},
				rawDocs: map[string][]byte{tc.name: []byte("data: " + b64)},
			}
			var sawTok atomic.Bool
			src.SetBatchPayloadPrefetcher(func(_ context.Context, ms []*models.Mock) error {
				for _, m := range ms {
					if m.Spec.HTTPReq != nil {
						for _, v := range m.Spec.HTTPReq.Header {
							if v == tok {
								sawTok.Store(true)
							}
						}
					}
					if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 &&
						m.Spec.GenericRequests[0].Message[0].Data == b64 {
						sawTok.Store(true)
					}
				}
				return nil
			})
			src.SetPayloadMutator(func(_ context.Context, _ *models.Mock) error { return nil })

			stub := full.ShallowCopy()
			stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: 0, Length: len(b64) + 6, Name: tc.name})

			if _, err := models.ForEachPayload(ctx, []*models.Mock{stub}, 1<<20, func(_ int, _ *models.Mock) error { return nil }); err != nil {
				t.Fatalf("ForEachPayload: %v", err)
			}
			if !sawTok.Load() {
				t.Fatalf("kind %q base64 ENC payload token was not extracted into prefetch carrier", tc.kind)
			}
			if got := src.decodeHits.Load(); got != 2 {
				t.Fatalf("kind %q YAML decodes = %d, want 2 (Pass 1 whole-message decode on marker hit + Pass 2 stream)", tc.kind, got)
			}
		})
	}
}

func TestWholeBatchPrefetchWrappedBase64FallsBackAndPrefetchesAllTokens(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1700000000, 0).UTC()
	tok1 := makeParityEncToken("wrap1", 1)
	tok2 := makeParityEncToken("wrap2", 2)

	wrap76 := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i += 76 {
			end := i + 76
			if end > len(s) {
				end = len(s)
			}
			if i > 0 {
				b.WriteString("\n          ")
			}
			b.WriteString(s[i:end])
		}
		return b.String()
	}

	// Single-line 2-token across GENERIC, MySQL, PostgresV3, KAFKA: Pass 1 decodes the
	// whole message on any marker hit (decodeHits==2) and preserves GenericRequests/GenericResponses.
	for _, kind := range []models.Kind{models.GENERIC, models.MySQL, models.PostgresV3, models.KAFKA} {
		t.Run("single_line_2tok_"+string(kind), func(t *testing.T) {
			f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
			f2 := base64.StdEncoding.EncodeToString([]byte("resp=" + tok2))
			full := &models.Mock{
				Version: models.GetVersion(),
				Name:    "sl-" + string(kind),
				Kind:    kind,
				Spec: models.MockSpec{
					ReqTimestampMock: base,
					ResTimestampMock: base.Add(time.Microsecond),
					GenericRequests:  []models.Payload{{Message: []models.OutputBinary{{Type: "base64", Data: f1}}}},
					GenericResponses: []models.Payload{{Message: []models.OutputBinary{{Type: "base64", Data: f2}}}},
				},
			}
			raw := []byte("kind: " + string(kind) + "\nspec:\n  genericRequests:\n    - message:\n        - data: " + f1 + "\n          type: base64\n  genericResponses:\n    - message:\n        - data: " + f2 + "\n          type: base64\n")
			src := &parityStreamSource{
				docs:    map[string]*models.Mock{full.Name: full},
				rawDocs: map[string][]byte{full.Name: raw},
			}
			var sawReq, sawResp bool
			src.SetBatchPayloadPrefetcher(func(_ context.Context, ms []*models.Mock) error {
				for _, m := range ms {
					if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 &&
						m.Spec.GenericRequests[0].Message[0].Data == f1 {
						sawReq = true
					}
					if len(m.Spec.GenericResponses) > 0 && len(m.Spec.GenericResponses[0].Message) > 0 &&
						m.Spec.GenericResponses[0].Message[0].Data == f2 {
						sawResp = true
					}
				}
				return nil
			})
			src.SetPayloadMutator(func(_ context.Context, _ *models.Mock) error { return nil })
			stub := full.ShallowCopy()
			stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: 0, Length: len(raw), Name: full.Name})
			if _, err := models.ForEachPayload(ctx, []*models.Mock{stub}, 1<<20, func(_ int, _ *models.Mock) error { return nil }); err != nil {
				t.Fatalf("ForEachPayload: %v", err)
			}
			if !sawReq || !sawResp {
				t.Fatalf("kind %s missing base64 payloads in prefetch batch: sawReq=%v sawResp=%v", kind, sawReq, sawResp)
			}
			if got := src.decodeHits.Load(); got != 2 {
				t.Fatalf("kind %s decodeHits=%d, want 2 (Pass 1 whole-message decode on marker hit + Pass 2 stream)", kind, got)
			}
		})
	}

	// Wrapped 76-char base64 Case A (single-line tok1 + wrapped tok2) & Case B (one wrapped scalar with tok1+tok2):
	// Pass 1 must fall back to decode() (decodeHits==2) and preserve GenericRequests/GenericResponses for bp.
	f1 := base64.StdEncoding.EncodeToString([]byte("req=" + tok1))
	f2Plain := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 55) + tok2))
	fBPlain := base64.StdEncoding.EncodeToString([]byte(tok1 + " " + tok2))

	for _, tc := range []struct {
		name string
		raw  []byte
		req  string
		resp string
	}{
		{
			name: "wrapped76_caseA_single_plus_wrapped",
			raw:  []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: " + f1 + "\n  genericResponses:\n    - message:\n        - data: >-\n          " + wrap76(f2Plain) + "\n"),
			req:  f1,
			resp: f2Plain,
		},
		{
			name: "wrapped76_caseB_one_wrapped_two_tokens",
			raw:  []byte("kind: Generic\nspec:\n  genericRequests:\n    - message:\n        - data: >-\n          " + wrap76(fBPlain) + "\n"),
			req:  fBPlain,
			resp: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := &models.Mock{
				Version: models.GetVersion(),
				Name:    tc.name,
				Kind:    models.GENERIC,
				Spec: models.MockSpec{
					ReqTimestampMock: base,
					ResTimestampMock: base.Add(time.Microsecond),
					GenericRequests:  []models.Payload{{Message: []models.OutputBinary{{Type: "base64", Data: tc.req}}}},
				},
			}
			if tc.resp != "" {
				full.Spec.GenericResponses = []models.Payload{{Message: []models.OutputBinary{{Type: "base64", Data: tc.resp}}}}
			}
			src := &parityStreamSource{
				docs:    map[string]*models.Mock{full.Name: full},
				rawDocs: map[string][]byte{full.Name: tc.raw},
			}
			var batchSawReq, batchSawResp bool
			src.SetBatchPayloadPrefetcher(func(_ context.Context, ms []*models.Mock) error {
				for _, m := range ms {
					if len(m.Spec.GenericRequests) > 0 && len(m.Spec.GenericRequests[0].Message) > 0 && m.Spec.GenericRequests[0].Message[0].Data == tc.req {
						batchSawReq = true
					}
					if tc.resp == "" || (len(m.Spec.GenericResponses) > 0 && len(m.Spec.GenericResponses[0].Message) > 0 && m.Spec.GenericResponses[0].Message[0].Data == tc.resp) {
						batchSawResp = true
					}
				}
				return nil
			})
			src.SetPayloadMutator(func(_ context.Context, _ *models.Mock) error { return nil })
			stub := full.ShallowCopy()
			stub.LeavePayloadOnDisk(src, models.PayloadAt{Offset: 0, Length: len(tc.raw), Name: full.Name})
			if _, err := models.ForEachPayload(ctx, []*models.Mock{stub}, 1<<20, func(_ int, _ *models.Mock) error { return nil }); err != nil {
				t.Fatalf("ForEachPayload: %v", err)
			}
			if !batchSawReq || !batchSawResp {
				t.Fatalf("%s: Pass 1 did not fall back to decode() with full base64 fields (req=%v resp=%v)", tc.name, batchSawReq, batchSawResp)
			}
			if got := src.decodeHits.Load(); got != 2 {
				t.Fatalf("%s: decodeHits=%d, want 2 (Pass 1 wrapped fallback + Pass 2 stream)", tc.name, got)
			}
		})
	}
}
