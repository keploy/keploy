package reportdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	"go.keploy.io/server/v3/pkg/platform/safeyaml"
	"go.keploy.io/server/v3/utils"
)

const maxJSONSkipDepth = 10000

// errDuplicateJSONTests signals that a JSON report defines more than one
// top-level key folding to "tests". StreamReport falls back to bounded
// whole-file decode when the file fits boundedFallbackBytes so last-key-wins
// semantics match encoding/json, and fails closed above the cap.
var errDuplicateJSONTests = errors.New("duplicate JSON tests key")

func streamJSONReport(
	ctx context.Context,
	r io.Reader,
	maxItem int64,
	onTest func(*models.TestResult) error,
) (*models.TestReport, streamMeta, error) {
	var meta streamMeta
	if maxItem <= 0 {
		maxItem = DefaultMaxItemBytes
	}

	chunkMax := maxItem / 2
	if chunkMax < 64 {
		chunkMax = 64
	}
	if chunkMax > readBufferSize {
		chunkMax = readBufferSize
	}

	br := &boundedJSONReader{
		ctx:          ctx,
		r:            r,
		maxItemBytes: maxItem,
		maxReadChunk: chunkMax,
		itemStartOff: 0,
	}

	dec := json.NewDecoder(br)

	tok, err := dec.Token()
	if err != nil {
		return nil, meta, wrapJSONReadErr(err)
	}
	if tok == nil {
		if err := ensureNoTrailingJSON(dec); err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		return &models.TestReport{}, meta, nil
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected JSON object, got %v", utils.Emoji, tok)
	}

	// Preserve head fields in exact file order (never map-sorted) so duplicate
	// or case-variant keys resolve identically to encoding/json without a
	// json.Marshal(map) round trip, while bounding total head size by maxItem.
	var headBuf bytes.Buffer
	headBuf.WriteByte('{')
	headEntries := 0
	seenTestsKey := false

	for dec.More() {
		if err := ctx.Err(); err != nil {
			return nil, meta, err
		}
		br.armItem(dec.InputOffset())
		keyTok, err := dec.Token()
		if err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected JSON string key, got %v", utils.Emoji, keyTok)
		}

		if strings.EqualFold(key, "tests") {
			if seenTestsKey {
				return nil, meta, fmt.Errorf("%w: %s failed to decode the report file. error: duplicate JSON key %q", errDuplicateJSONTests, utils.Emoji, key)
			}
			seenTestsKey = true
			br.armItem(dec.InputOffset())
			valTok, err := dec.Token()
			if err != nil {
				return nil, meta, wrapJSONReadErr(err)
			}
			if valTok == nil {
				continue
			}
			d, ok := valTok.(json.Delim)
			if !ok || d != '[' {
				return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected tests array, got %v", utils.Emoji, valTok)
			}
			meta.hasTests = true

			count := 0
			for dec.More() {
				if err := ctx.Err(); err != nil {
					return nil, meta, err
				}
				startOff := dec.InputOffset()
				br.armItem(startOff)
				var tc models.TestResult
				if err := dec.Decode(&tc); err != nil {
					return nil, meta, wrapJSONReadErr(err)
				}
				span := dec.InputOffset() - startOff
				if span > maxItem {
					return nil, meta, fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
				}
				count++
				if onTest != nil {
					if err := onTest(&tc); err != nil {
						if errors.Is(err, ErrStopIteration) {
							meta.stoppedEarly = true
							head, herr := decodeJSONHeadBuf(&headBuf)
							return head, meta, herr
						}
						return nil, meta, err
					}
				}
			}
			if count == 0 {
				meta.nonNilEmpty = true
			}
			br.armItem(dec.InputOffset())
			endTok, err := dec.Token()
			if err != nil {
				return nil, meta, wrapJSONReadErr(err)
			}
			if d, ok := endTok.(json.Delim); !ok || d != ']' {
				return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected ']', got %v", utils.Emoji, endTok)
			}
			continue
		}

		startOff := dec.InputOffset()
		br.armItem(startOff)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		if dec.InputOffset()-startOff > maxItem {
			return nil, meta, fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(maxItem))
		}
		var keyBuf bytes.Buffer
		writeJSONQuotedString(&keyBuf, key)
		comma := int64(0)
		if headEntries > 0 {
			comma = 1
		}
		// Include the separator comma (if any), ':', raw value, and the
		// closing '}' appended by decodeJSONHeadBuf.
		if int64(headBuf.Len())+comma+int64(keyBuf.Len())+1+int64(len(raw))+1 > maxItem {
			return nil, meta, fmt.Errorf("%w: report head exceeds %s limit", ErrItemTooLarge, formatByteSize(maxItem))
		}
		if headEntries > 0 {
			headBuf.WriteByte(',')
		}
		headBuf.Write(keyBuf.Bytes())
		headBuf.WriteByte(':')
		headBuf.Write(raw)
		headEntries++
	}

	br.armItem(dec.InputOffset())
	endTok, err := dec.Token()
	if err != nil {
		return nil, meta, wrapJSONReadErr(err)
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected '}', got %v", utils.Emoji, endTok)
	}

	if err := ensureNoTrailingJSON(dec); err != nil {
		return nil, meta, wrapJSONReadErr(err)
	}

	head, err := decodeJSONHeadBuf(&headBuf)
	if err != nil {
		return nil, meta, err
	}
	return head, meta, nil
}

// writeJSONQuotedString appends s as a valid JSON string literal without
// invoking json.Marshal on any map or struct.
func writeJSONQuotedString(b *bytes.Buffer, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

func decodeJSONHeadBuf(headBuf *bytes.Buffer) (*models.TestReport, error) {
	headBuf.WriteByte('}')
	var head models.TestReport
	if err := json.Unmarshal(headBuf.Bytes(), &head); err != nil {
		return nil, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
	}
	return &head, nil
}

func ensureNoTrailingJSON(dec *json.Decoder) error {
	tok, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("unexpected trailing JSON token %v", tok)
}

func wrapJSONReadErr(err error) error {
	if errors.Is(err, ErrItemTooLarge) || errors.Is(err, safeyaml.ErrSizeChanged) || safeyaml.IsRefused(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
}

type boundedJSONReader struct {
	ctx          context.Context
	r            io.Reader
	maxItemBytes int64
	maxReadChunk int64
	totalRead    int64
	itemStartOff int64
}

func (b *boundedJSONReader) armItem(startOff int64) {
	if startOff < 0 {
		startOff = 0
	}
	b.itemStartOff = startOff
}

func (b *boundedJSONReader) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if b.maxItemBytes > 0 {
		maxAllowed := b.itemStartOff + b.maxItemBytes + b.maxReadChunk
		if b.totalRead >= maxAllowed {
			return 0, fmt.Errorf("%w: exceeds %s per-item limit", ErrItemTooLarge, formatByteSize(b.maxItemBytes))
		}
		rem := maxAllowed - b.totalRead
		if int64(len(p)) > rem {
			p = p[:rem]
		}
	}
	if b.maxReadChunk > 0 && int64(len(p)) > b.maxReadChunk {
		p = p[:b.maxReadChunk]
	}
	n, err := b.r.Read(p)
	b.totalRead += int64(n)
	return n, err
}

func readNonSpaceJSONByte(br *bufio.Reader) (byte, error) {
	for {
		b, err := br.ReadByte()
		if err != nil {
			return 0, err
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b, nil
		}
	}
}

// hasDuplicateJSONTestsKey performs an O(1)-memory scan of a JSON object's
// top-level keys to report whether more than one key folds to "tests".
// Malformed inputs return false so the primary streaming decoder reports the
// exact syntax error.
func hasDuplicateJSONTestsKey(ctx context.Context, r io.Reader) bool {
	br := bufio.NewReaderSize(r, 64<<10)
	b, err := readNonSpaceJSONByte(br)
	if err != nil || b != '{' {
		return false
	}
	testsSeen := 0
	var keyBuf [64]byte
	for {
		if ctx.Err() != nil {
			return false
		}
		b, err = readNonSpaceJSONByte(br)
		if err != nil {
			return false
		}
		if b == '}' {
			return false
		}
		if b != '"' {
			return false
		}
		klen := 0
		keyBuf[klen] = '"'
		klen++
		tooLong := false
		esc := false
		for {
			c, rerr := br.ReadByte()
			if rerr != nil {
				return false
			}
			if !tooLong {
				if klen < len(keyBuf) {
					keyBuf[klen] = c
					klen++
				} else {
					tooLong = true
				}
			}
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				break
			}
		}
		if !tooLong {
			var key string
			if json.Unmarshal(keyBuf[:klen], &key) == nil && strings.EqualFold(key, "tests") {
				testsSeen++
				if testsSeen >= 2 {
					return true
				}
			}
		}
		b, err = readNonSpaceJSONByte(br)
		if err != nil || b != ':' {
			return false
		}
		if !skipTopLevelJSONValue(ctx, br) {
			return false
		}
		b, err = readNonSpaceJSONByte(br)
		if err != nil {
			return false
		}
		if b == '}' {
			return false
		}
		if b != ',' {
			return false
		}
	}
}

func skipTopLevelJSONValue(ctx context.Context, br *bufio.Reader) bool {
	b, err := readNonSpaceJSONByte(br)
	if err != nil {
		return false
	}
	switch b {
	case '"':
		esc := false
		for {
			c, rerr := br.ReadByte()
			if rerr != nil {
				return false
			}
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				return true
			}
		}
	case '{', '[':
		depth := 1
		inStr := false
		esc := false
		steps := 0
		for depth > 0 {
			steps++
			if steps&0x3fff == 0 && ctx.Err() != nil {
				return false
			}
			c, rerr := br.ReadByte()
			if rerr != nil {
				return false
			}
			if inStr {
				if esc {
					esc = false
					continue
				}
				switch c {
				case '\\':
					esc = true
				case '"':
					inStr = false
				}
				continue
			}
			switch c {
			case '"':
				inStr = true
			case '{', '[':
				depth++
				if depth > maxJSONSkipDepth {
					return false
				}
			case '}', ']':
				depth--
			}
		}
		return true
	default:
		for {
			c, rerr := br.ReadByte()
			if rerr != nil {
				return errors.Is(rerr, io.EOF)
			}
			switch c {
			case ',', '}', ']', ' ', '\t', '\r', '\n':
				_ = br.UnreadByte()
				return true
			}
		}
	}
}
