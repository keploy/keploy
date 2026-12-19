package reportdb

import (
	"bufio"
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

func streamJSONReport(
	ctx context.Context,
	r io.Reader,
	maxItem int64,
	skipTests bool,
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
		ctx:           ctx,
		r:             r,
		maxItemBytes:  maxItem,
		maxReadChunk:  chunkMax,
		itemStartOff:  0,
		unboundedItem: false,
	}

	dec := json.NewDecoder(br)
	var decBaseOff int64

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

	headFields := make(map[string]json.RawMessage)
	rootClosed := false

	for dec.More() {
		if err := ctx.Err(); err != nil {
			return nil, meta, err
		}
		br.armItem(decBaseOff + dec.InputOffset())
		keyTok, err := dec.Token()
		if err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected JSON string key, got %v", utils.Emoji, keyTok)
		}

		if strings.EqualFold(key, "tests") {
			br.armItem(decBaseOff + dec.InputOffset())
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
			if skipTests {
				br.unboundedItem = true
				tailBufSize := 32 << 10
				if int(chunkMax/2) < tailBufSize {
					tailBufSize = int(chunkMax / 2)
				}
				if tailBufSize < 16 {
					tailBufSize = 16
				}
				tailR := bufio.NewReaderSize(io.MultiReader(dec.Buffered(), br), tailBufSize)
				if err := skipJSONArrayBytes(ctx, tailR); err != nil {
					br.unboundedItem = false
					return nil, meta, wrapJSONReadErr(err)
				}
				br.armItem(br.totalRead - int64(tailR.Buffered()))
				br.unboundedItem = false

				b, err := readNonSpaceJSONByte(tailR)
				if err != nil {
					return nil, meta, wrapJSONReadErr(err)
				}
				switch b {
				case '}':
					rootClosed = true
					dec = json.NewDecoder(tailR)
					decBaseOff = br.totalRead - int64(tailR.Buffered())
					br.armItem(decBaseOff)
				case ',':
					dec = json.NewDecoder(io.MultiReader(strings.NewReader("{"), tailR))
					decBaseOff = br.totalRead - int64(tailR.Buffered()) - 1
					br.armItem(decBaseOff)
					if _, err := dec.Token(); err != nil {
						return nil, meta, wrapJSONReadErr(err)
					}
				default:
					return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected ',' or '}' after tests array, got %q", utils.Emoji, b)
				}
				if rootClosed {
					break
				}
				continue
			}

			count := 0
			for dec.More() {
				if err := ctx.Err(); err != nil {
					return nil, meta, err
				}
				startOff := dec.InputOffset()
				br.armItem(decBaseOff + startOff)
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
							head, herr := decodeJSONHeadFields(headFields)
							return head, meta, herr
						}
						return nil, meta, err
					}
				}
			}
			if count == 0 {
				meta.nonNilEmpty = true
			}
			br.armItem(decBaseOff + dec.InputOffset())
			endTok, err := dec.Token()
			if err != nil {
				return nil, meta, wrapJSONReadErr(err)
			}
			if d, ok := endTok.(json.Delim); !ok || d != ']' {
				return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected ']', got %v", utils.Emoji, endTok)
			}
			continue
		}

		br.armItem(decBaseOff + dec.InputOffset())
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		headFields[key] = raw
	}

	if !rootClosed {
		br.armItem(decBaseOff + dec.InputOffset())
		endTok, err := dec.Token()
		if err != nil {
			return nil, meta, wrapJSONReadErr(err)
		}
		if d, ok := endTok.(json.Delim); !ok || d != '}' {
			return nil, meta, fmt.Errorf("%s failed to decode the report file. error: expected '}', got %v", utils.Emoji, endTok)
		}
	}

	if err := ensureNoTrailingJSON(dec); err != nil {
		return nil, meta, wrapJSONReadErr(err)
	}

	head, err := decodeJSONHeadFields(headFields)
	if err != nil {
		return nil, meta, err
	}
	return head, meta, nil
}

func decodeJSONHeadFields(headFields map[string]json.RawMessage) (*models.TestReport, error) {
	var head models.TestReport
	if len(headFields) == 0 {
		return &head, nil
	}
	b, err := json.Marshal(headFields)
	if err != nil {
		return nil, fmt.Errorf("%s failed to decode the report file. error: %w", utils.Emoji, err)
	}
	if err := json.Unmarshal(b, &head); err != nil {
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
	ctx           context.Context
	r             io.Reader
	maxItemBytes  int64
	maxReadChunk  int64
	totalRead     int64
	itemStartOff  int64
	unboundedItem bool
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
	if !b.unboundedItem && b.maxItemBytes > 0 {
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

func skipJSONArrayBytes(ctx context.Context, br *bufio.Reader) error {
	b, err := readNonSpaceJSONByte(br)
	if err != nil {
		return err
	}
	if b == ']' {
		return nil
	}
	if err := br.UnreadByte(); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := skipOneJSONValueBytes(ctx, br); err != nil {
			return err
		}
		sep, err := readNonSpaceJSONByte(br)
		if err != nil {
			return err
		}
		switch sep {
		case ',':
			continue
		case ']':
			return nil
		default:
			return fmt.Errorf("expected ',' or ']' in JSON tests array, got %q", sep)
		}
	}
}

func skipOneJSONValueBytes(ctx context.Context, br *bufio.Reader) error {
	first, err := readNonSpaceJSONByte(br)
	if err != nil {
		return err
	}
	var count int64
	nextByte := func() (byte, error) {
		count++
		if count&0x3fff == 0 {
			if cerr := ctx.Err(); cerr != nil {
				return 0, cerr
			}
		}
		return br.ReadByte()
	}
	skipString := func() error {
		for {
			b, err := nextByte()
			if err != nil {
				return err
			}
			if b == '\\' {
				if _, err := nextByte(); err != nil {
					return err
				}
				continue
			}
			if b == '"' {
				return nil
			}
			if b < 0x20 {
				return fmt.Errorf("invalid control character 0x%02x in JSON string", b)
			}
		}
	}

	switch first {
	case '"':
		return skipString()
	case '{', '[':
		const maxSkipJSONDepth = 10000
		stack := []byte{first}
		for len(stack) > 0 {
			b, err := nextByte()
			if err != nil {
				return err
			}
			switch b {
			case '"':
				if err := skipString(); err != nil {
					return err
				}
			case '{', '[':
				if len(stack) >= maxSkipJSONDepth {
					return fmt.Errorf("JSON nesting depth exceeds %d", maxSkipJSONDepth)
				}
				stack = append(stack, b)
			case '}':
				if stack[len(stack)-1] != '{' {
					return fmt.Errorf("mismatched '}' in JSON value")
				}
				stack = stack[:len(stack)-1]
			case ']':
				if stack[len(stack)-1] != '[' {
					return fmt.Errorf("mismatched ']' in JSON value")
				}
				stack = stack[:len(stack)-1]
			}
		}
		return nil
	default:
		for {
			b, err := nextByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			switch b {
			case ' ', '\t', '\r', '\n', ',', ']', '}':
				_ = br.UnreadByte()
				return nil
			}
		}
	}
}
