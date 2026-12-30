package generic

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations"
	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/dynamicval"
	"go.keploy.io/server/v3/pkg/models"
)

type tdsRPCParam struct {
	name   string
	isNull bool
	isGUID bool
	val    string
}

type tdsRPCRequest struct {
	procID   uint16
	procName string
	params   []tdsRPCParam
}

var (
	tdsParamDeclSizeRe = regexp.MustCompile(`(?i)\b(n?var(?:char|binary)|n?char|binary|decimal|numeric)\s*\(\s*(?:\d+(?:\s*,\s*\d+)?|max)\s*\)`)
	tdsNQuotePrefixRe  = regexp.MustCompile(`(^|[\s(,=])N'`)
)

// reassembleTDSPacket validates and reassembles single- or multi-packet MS-TDS
// 0x01 (SQL_BATCH) and 0x03 (RPC Request) frames.
func reassembleTDSPacket(raw []byte) (pktType byte, payload []byte, ok bool) {
	if len(raw) < 16 {
		return 0, nil, false
	}
	pktType = raw[0]
	if pktType != 0x01 && pktType != 0x03 {
		return 0, nil, false
	}
	pos := 0
	pktCount := 0
	var out []byte
	for pos < len(raw) {
		if pos+8 > len(raw) {
			return 0, nil, false
		}
		if raw[pos] != pktType {
			return 0, nil, false
		}
		status := raw[pos+1]
		if (status &^ 0x1b) != 0 {
			return 0, nil, false
		}
		if raw[pos+4] != 0x00 || raw[pos+5] != 0x00 || raw[pos+7] != 0x00 {
			return 0, nil, false
		}
		pktLen := int(binary.BigEndian.Uint16(raw[pos+2 : pos+4]))
		if pktLen < 8 || pos+pktLen > len(raw) {
			return 0, nil, false
		}
		eom := (status & 0x01) != 0
		if pktCount == 0 && eom {
			if pos+pktLen != len(raw) {
				return 0, nil, false
			}
			return pktType, raw[8:pktLen], true
		}
		if out == nil {
			out = make([]byte, 0, len(raw)-8)
		}
		out = append(out, raw[pos+8:pos+pktLen]...)
		pos += pktLen
		pktCount++
		if eom {
			if pos != len(raw) {
				return 0, nil, false
			}
			return pktType, out, true
		}
		if pktCount > 1024 {
			return 0, nil, false
		}
	}
	return 0, nil, false
}

func decodeUTF16LEString(b []byte) (string, bool) {
	if len(b)%2 != 0 {
		return "", false
	}
	if len(b) == 0 {
		return "", true
	}
	u16 := make([]uint16, len(b)/2)
	for i := range u16 {
		u16[i] = binary.LittleEndian.Uint16(b[i*2 : i*2+2])
	}
	return string(utf16.Decode(u16)), true
}

func readTDSPLPBytes(b []byte, pos int) ([]byte, bool, int, bool) {
	if pos+8 > len(b) {
		return nil, false, pos, false
	}
	totalLen := binary.LittleEndian.Uint64(b[pos : pos+8])
	pos += 8
	if totalLen == 0xffffffffffffffff {
		return nil, true, pos, true
	}
	var out []byte
	for chunks := 0; chunks < 4096; chunks++ {
		if pos+4 > len(b) {
			return nil, false, pos, false
		}
		chunkLenU32 := binary.LittleEndian.Uint32(b[pos : pos+4])
		pos += 4
		if chunkLenU32 == 0 {
			return out, false, pos, true
		}
		if uint64(chunkLenU32) > uint64(len(b)-pos) {
			return nil, false, pos, false
		}
		chunkLen := int(chunkLenU32)
		if len(out)+chunkLen > maxGenericDynamicValBytes {
			return nil, false, pos, false
		}
		out = append(out, b[pos:pos+chunkLen]...)
		pos += chunkLen
	}
	return nil, false, pos, false
}

func formatTDSGUID(b []byte) string {
	d1 := binary.LittleEndian.Uint32(b[0:4])
	d2 := binary.LittleEndian.Uint16(b[4:6])
	d3 := binary.LittleEndian.Uint16(b[6:8])
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		d1, d2, d3,
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16],
	)
}

func formatTDSDateTime4(b []byte) string {
	days := int(binary.LittleEndian.Uint16(b[0:2]))
	mins := int(binary.LittleEndian.Uint16(b[2:4]))
	base := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	t := base.AddDate(0, 0, days).Add(time.Duration(mins) * time.Minute)
	return t.Format(time.RFC3339)
}

func formatTDSDateTime(b []byte) string {
	days := int(int32(binary.LittleEndian.Uint32(b[0:4])))
	ticks := uint64(binary.LittleEndian.Uint32(b[4:8]))
	ns := (ticks * 1_000_000_000) / 300
	base := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	t := base.AddDate(0, 0, days).Add(time.Duration(ns))
	return t.Format(time.RFC3339Nano)
}

func decodeTDSTimeTicksNS(b []byte, scale byte) (time.Duration, bool) {
	if scale > 7 {
		return 0, false
	}
	var ticks uint64
	for i := len(b) - 1; i >= 0; i-- {
		ticks = (ticks << 8) | uint64(b[i])
	}
	mult := uint64(1)
	for i := scale; i < 9; i++ {
		mult *= 10
	}
	const maxDayNS = uint64(24 * time.Hour)
	if ticks > maxDayNS/mult {
		return 0, false
	}
	return time.Duration(ticks * mult), true
}

func decodeTDSDays0001(b []byte) (int, bool) {
	days := int(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16)
	// MS-TDS date/datetime2/datetimeoffset max is 9999-12-31 (3652058 days).
	if days > 3652058 {
		return 0, false
	}
	return days, true
}

func formatTDSMoneyInt64(v int64) string {
	neg := v < 0
	var u uint64
	if neg {
		u = uint64(-v)
	} else {
		u = uint64(v)
	}
	whole := u / 10000
	frac := u % 10000
	if neg {
		return fmt.Sprintf("-%d.%04d", whole, frac)
	}
	return fmt.Sprintf("%d.%04d", whole, frac)
}

func formatTDSDecimal(sign byte, magLE []byte, scale byte) string {
	magBE := make([]byte, len(magLE))
	for i := range magLE {
		magBE[len(magLE)-1-i] = magLE[i]
	}
	n := new(big.Int).SetBytes(magBE)
	s := n.String()
	sc := int(scale)
	if sc > 0 {
		if len(s) <= sc {
			s = strings.Repeat("0", sc-len(s)+1) + s
		}
		cut := len(s) - sc
		s = s[:cut] + "." + s[cut:]
	}
	if sign == 0 && n.Sign() > 0 {
		return "-" + s
	}
	return s
}

func parseTDSRPCRequest(payload []byte) (tdsRPCRequest, bool) {
	return parseTDSRPCRequestOpts(payload, false)
}

func parseTDSRPCRequestOpts(payload []byte, stopAtBatchSep bool) (tdsRPCRequest, bool) {
	rpcBody := skipTDSAllHeaders(payload)
	if len(rpcBody) < 6 {
		return tdsRPCRequest{}, false
	}
	var req tdsRPCRequest
	pos := 0
	nameLen := binary.LittleEndian.Uint16(rpcBody[0:2])
	if nameLen == 0xffff {
		req.procID = binary.LittleEndian.Uint16(rpcBody[2:4])
		pos = 6 // 2 (0xFFFF) + 2 (procID) + 2 (OptionFlags)
	} else {
		if nameLen == 0 || nameLen > 128 {
			return tdsRPCRequest{}, false
		}
		endName := 2 + int(nameLen)*2
		if endName+2 > len(rpcBody) {
			return tdsRPCRequest{}, false
		}
		name, okName := decodeUTF16LEString(rpcBody[2:endName])
		if !okName {
			return tdsRPCRequest{}, false
		}
		req.procName = name
		switch strings.ToLower(name) {
		case "sp_executesql":
			req.procID = 10
		case "sp_prepare":
			req.procID = 11
		case "sp_execute":
			req.procID = 12
		case "sp_prepexec":
			req.procID = 13
		case "sp_unprepare":
			req.procID = 15
		}
		pos = endName + 2 // skip OptionFlags
	}

	for pos < len(rpcBody) {
		if stopAtBatchSep && len(req.params) > 0 && (rpcBody[pos] == 0xFF || rpcBody[pos] == 0xFE) {
			return req, true
		}
		pNameLen := int(rpcBody[pos])
		pos++
		if pos+pNameLen*2+2 > len(rpcBody) {
			return tdsRPCRequest{}, false
		}
		pName, okName := decodeUTF16LEString(rpcBody[pos : pos+pNameLen*2])
		if !okName {
			return tdsRPCRequest{}, false
		}
		pos += pNameLen * 2
		pos++ // StatusFlags
		typeID := rpcBody[pos]
		pos++

		var p tdsRPCParam
		p.name = pName
		switch typeID {
		case 0x1f: // NULLTYPE
			p.isNull = true
		case 0x30: // INT1TYPE
			if pos+1 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatUint(uint64(rpcBody[pos]), 10)
			pos++
		case 0x32: // BITTYPE
			if pos+1 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			if rpcBody[pos] != 0 {
				p.val = "1"
			} else {
				p.val = "0"
			}
			pos++
		case 0x34: // INT2TYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatInt(int64(int16(binary.LittleEndian.Uint16(rpcBody[pos:pos+2]))), 10)
			pos += 2
		case 0x38: // INT4TYPE
			if pos+4 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatInt(int64(int32(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 10)
			pos += 4
		case 0x7f: // INT8TYPE
			if pos+8 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatInt(int64(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 10)
			pos += 8
		case 0x3b: // FLT4TYPE
			if pos+4 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 'f', -1, 32)
			pos += 4
		case 0x3e: // FLT8TYPE
			if pos+8 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 'f', -1, 64)
			pos += 8
		case 0x3a: // DATETIM4TYPE
			if pos+4 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = formatTDSDateTime4(rpcBody[pos : pos+4])
			pos += 4
		case 0x3d: // DATETIMETYPE
			if pos+8 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = formatTDSDateTime(rpcBody[pos : pos+8])
			pos += 8
		case 0x7a: // MONEY4TYPE
			if pos+4 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = formatTDSMoneyInt64(int64(int32(binary.LittleEndian.Uint32(rpcBody[pos : pos+4]))))
			pos += 4
		case 0x3c: // MONEYTYPE
			if pos+8 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			hi := int64(int32(binary.LittleEndian.Uint32(rpcBody[pos : pos+4])))
			lo := uint64(binary.LittleEndian.Uint32(rpcBody[pos+4 : pos+8]))
			p.val = formatTDSMoneyInt64((hi << 32) | int64(lo))
			pos += 8
		case 0x24: // GUIDTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if actLen == 0 {
				p.isNull = true
			} else if actLen == 16 && pos+16 <= len(rpcBody) {
				p.val = formatTDSGUID(rpcBody[pos : pos+16])
				p.isGUID = true
				pos += 16
			} else {
				return tdsRPCRequest{}, false
			}
		case 0x26: // INTNTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			switch actLen {
			case 0:
				p.isNull = true
			case 1:
				p.val = strconv.FormatUint(uint64(rpcBody[pos]), 10)
			case 2:
				p.val = strconv.FormatInt(int64(int16(binary.LittleEndian.Uint16(rpcBody[pos:pos+2]))), 10)
			case 4:
				p.val = strconv.FormatInt(int64(int32(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 10)
			case 8:
				p.val = strconv.FormatInt(int64(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 10)
			default:
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x68: // BITNTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			switch actLen {
			case 0:
				p.isNull = true
			case 1:
				if rpcBody[pos] != 0 {
					p.val = "1"
				} else {
					p.val = "0"
				}
			default:
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x6d: // FLTNTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			switch actLen {
			case 0:
				p.isNull = true
			case 4:
				p.val = strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 'f', -1, 32)
			case 8:
				p.val = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 'f', -1, 64)
			default:
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x6e: // MONEYNTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			switch actLen {
			case 0:
				p.isNull = true
			case 4:
				p.val = formatTDSMoneyInt64(int64(int32(binary.LittleEndian.Uint32(rpcBody[pos : pos+4]))))
			case 8:
				hi := int64(int32(binary.LittleEndian.Uint32(rpcBody[pos : pos+4])))
				lo := uint64(binary.LittleEndian.Uint32(rpcBody[pos+4 : pos+8]))
				p.val = formatTDSMoneyInt64((hi << 32) | int64(lo))
			default:
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x6f: // DATETIMNTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			pos++ // maxLen
			actLen := int(rpcBody[pos])
			pos++
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			switch actLen {
			case 0:
				p.isNull = true
			case 4:
				p.val = formatTDSDateTime4(rpcBody[pos : pos+4])
			case 8:
				p.val = formatTDSDateTime(rpcBody[pos : pos+8])
			default:
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x6a, 0x6c: // DECIMALNTYPE, NUMERICNTYPE
			if pos+4 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			scale := rpcBody[pos+2]
			if scale > 38 {
				return tdsRPCRequest{}, false
			}
			actLen := int(rpcBody[pos+3])
			pos += 4
			if pos+actLen > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			if actLen == 0 {
				p.isNull = true
			} else if actLen >= 2 && actLen <= 17 {
				p.val = formatTDSDecimal(rpcBody[pos], rpcBody[pos+1:pos+actLen], scale)
			} else {
				return tdsRPCRequest{}, false
			}
			pos += actLen
		case 0x28: // DATETYPE
			if pos+1 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			actLen := int(rpcBody[pos])
			pos++
			if actLen == 0 {
				p.isNull = true
			} else if actLen == 3 && pos+3 <= len(rpcBody) {
				days, okD := decodeTDSDays0001(rpcBody[pos : pos+3])
				if !okD {
					return tdsRPCRequest{}, false
				}
				t := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days)
				p.val = t.Format("2006-01-02")
				pos += 3
			} else {
				return tdsRPCRequest{}, false
			}
		case 0x29: // TIMETYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			scale := rpcBody[pos]
			actLen := int(rpcBody[pos+1])
			pos += 2
			if actLen == 0 {
				p.isNull = true
			} else if actLen >= 3 && actLen <= 5 && pos+actLen <= len(rpcBody) {
				dur, okT := decodeTDSTimeTicksNS(rpcBody[pos:pos+actLen], scale)
				if !okT {
					return tdsRPCRequest{}, false
				}
				t := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Add(dur)
				p.val = t.Format("15:04:05.9999999")
				pos += actLen
			} else {
				return tdsRPCRequest{}, false
			}
		case 0x2a: // DATETIME2TYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			scale := rpcBody[pos]
			actLen := int(rpcBody[pos+1])
			pos += 2
			if actLen == 0 {
				p.isNull = true
			} else if actLen >= 6 && actLen <= 8 && pos+actLen <= len(rpcBody) {
				timeLen := actLen - 3
				dur, okT := decodeTDSTimeTicksNS(rpcBody[pos:pos+timeLen], scale)
				if !okT {
					return tdsRPCRequest{}, false
				}
				days, okD := decodeTDSDays0001(rpcBody[pos+timeLen : pos+actLen])
				if !okD {
					return tdsRPCRequest{}, false
				}
				t := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days).Add(dur)
				p.val = t.Format(time.RFC3339Nano)
				pos += actLen
			} else {
				return tdsRPCRequest{}, false
			}
		case 0x2b: // DATETIMEOFFSETTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			scale := rpcBody[pos]
			actLen := int(rpcBody[pos+1])
			pos += 2
			if actLen == 0 {
				p.isNull = true
			} else if actLen >= 8 && actLen <= 10 && pos+actLen <= len(rpcBody) {
				timeLen := actLen - 5
				dur, okT := decodeTDSTimeTicksNS(rpcBody[pos:pos+timeLen], scale)
				if !okT {
					return tdsRPCRequest{}, false
				}
				days, okD := decodeTDSDays0001(rpcBody[pos+timeLen : pos+timeLen+3])
				if !okD {
					return tdsRPCRequest{}, false
				}
				tzMin := int(int16(binary.LittleEndian.Uint16(rpcBody[pos+timeLen+3 : pos+actLen])))
				if tzMin < -14*60 || tzMin > 14*60 {
					return tdsRPCRequest{}, false
				}
				loc := time.FixedZone("", tzMin*60)
				t := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days).Add(dur).In(loc)
				p.val = t.Format(time.RFC3339Nano)
				pos += actLen
			} else {
				return tdsRPCRequest{}, false
			}
		case 0xe7, 0xef: // NVARCHARTYPE, NCHARTYPE
			if pos+7 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			maxLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
			pos += 7 // 2 (maxLen) + 5 (collation)
			var rawVal []byte
			if maxLen == 0xffff {
				var isNull, okPLP bool
				rawVal, isNull, pos, okPLP = readTDSPLPBytes(rpcBody, pos)
				if !okPLP {
					return tdsRPCRequest{}, false
				}
				p.isNull = isNull
			} else {
				if pos+2 > len(rpcBody) {
					return tdsRPCRequest{}, false
				}
				actLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
				pos += 2
				if actLen == 0xffff {
					p.isNull = true
				} else {
					if pos+int(actLen) > len(rpcBody) {
						return tdsRPCRequest{}, false
					}
					rawVal = rpcBody[pos : pos+int(actLen)]
					pos += int(actLen)
				}
			}
			if !p.isNull {
				s, okStr := decodeUTF16LEString(rawVal)
				if !okStr {
					return tdsRPCRequest{}, false
				}
				p.val = s
			}
		case 0xa7, 0xaf: // BIGVARCHRTYPE, BIGCHARTYPE
			if pos+7 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			maxLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
			pos += 7 // 2 (maxLen) + 5 (collation)
			var rawVal []byte
			if maxLen == 0xffff {
				var isNull, okPLP bool
				rawVal, isNull, pos, okPLP = readTDSPLPBytes(rpcBody, pos)
				if !okPLP {
					return tdsRPCRequest{}, false
				}
				p.isNull = isNull
			} else {
				if pos+2 > len(rpcBody) {
					return tdsRPCRequest{}, false
				}
				actLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
				pos += 2
				if actLen == 0xffff {
					p.isNull = true
				} else {
					if pos+int(actLen) > len(rpcBody) {
						return tdsRPCRequest{}, false
					}
					rawVal = rpcBody[pos : pos+int(actLen)]
					pos += int(actLen)
				}
			}
			if !p.isNull {
				p.val = string(rawVal)
			}
		case 0xa5, 0xad: // BIGVARBINTYPE, BIGBINARYTYPE
			if pos+2 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			maxLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
			pos += 2
			var rawVal []byte
			if maxLen == 0xffff {
				var isNull, okPLP bool
				rawVal, isNull, pos, okPLP = readTDSPLPBytes(rpcBody, pos)
				if !okPLP {
					return tdsRPCRequest{}, false
				}
				p.isNull = isNull
			} else {
				if pos+2 > len(rpcBody) {
					return tdsRPCRequest{}, false
				}
				actLen := binary.LittleEndian.Uint16(rpcBody[pos : pos+2])
				pos += 2
				if actLen == 0xffff {
					p.isNull = true
				} else {
					if pos+int(actLen) > len(rpcBody) {
						return tdsRPCRequest{}, false
					}
					rawVal = rpcBody[pos : pos+int(actLen)]
					pos += int(actLen)
				}
			}
			if !p.isNull {
				if len(rawVal) > maxGenericDynamicValBytes {
					return tdsRPCRequest{}, false
				}
				p.val = hex.EncodeToString(rawVal)
				if len(rawVal) == 16 {
					p.isGUID = true
				}
			}
		default:
			return tdsRPCRequest{}, false
		}
		req.params = append(req.params, p)
	}
	return req, pos == len(rpcBody)
}

func normalizeTDSParamDeclSizes(decl string) string {
	return tdsParamDeclSizeRe.ReplaceAllString(decl, "${1}(*)")
}

func normalizeTDSSQLForMatch(sql string) string {
	return tdsNQuotePrefixRe.ReplaceAllString(sql, "${1}'")
}

type tdsSQLTokKind uint8

const (
	tdsSQLTokWord tdsSQLTokKind = iota
	tdsSQLTokString
	tdsSQLTokPunct
)

type tdsSQLTok struct {
	kind  tdsSQLTokKind
	text  string
	start int
	end   int
}

// tokenizeTDSSQL tokenizes a T-SQL statement into words/numbers, unquoted
// string literals (handling N'...' and doubled single-quote escapes), and
// punctuation while skipping SQL comments and whitespace.
func tokenizeTDSSQL(sql string) ([]tdsSQLTok, bool) {
	var toks []tdsSQLTok
	i := 0
	n := len(sql)
	for i < n {
		c := sql[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		// Line comment --...
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /*... */
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, false
			}
			continue
		}
		// Unicode string literal N'...' or standard string literal '...'
		if ((c == 'N' || c == 'n') && i+1 < n && sql[i+1] == '\'') || c == '\'' {
			start := i
			if c != '\'' {
				i++
			}
			i++ // skip opening '
			var sb strings.Builder
			closed := false
			for i < n {
				if sql[i] == '\'' {
					if i+1 < n && sql[i+1] == '\'' {
						sb.WriteByte('\'')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(sql[i])
				i++
			}
			if !closed {
				return nil, false
			}
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokString, text: sb.String(), start: start, end: i})
			continue
		}
		// Bracketed or double-quoted identifier [col] / "col"
		if c == '[' || c == '"' {
			closeCh := byte(']')
			if c == '"' {
				closeCh = '"'
			}
			start := i
			i++
			for i < n && sql[i] != closeCh {
				i++
			}
			if i >= n {
				return nil, false
			}
			i++
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i], start: start, end: i})
			continue
		}
		// Unary signed numeric literal (e.g. -0.003, +12, -9.5e-05) when
		// preceded by start-of-SQL, a non-')' operator/punctuation token, or a
		// SQL keyword (so binary subtraction like "a - 1" stays three tokens).
		if (c == '-' || c == '+') && i+1 < n && ((sql[i+1] >= '0' && sql[i+1] <= '9') || (sql[i+1] == '.' && i+2 < n && sql[i+2] >= '0' && sql[i+2] <= '9')) {
			unaryOK := len(toks) == 0
			if !unaryOK {
				prev := toks[len(toks)-1]
				if prev.kind == tdsSQLTokPunct && prev.text != ")" {
					unaryOK = true
				} else if prev.kind == tdsSQLTokWord && isTDSSQLKeyword(prev.text) {
					unaryOK = true
				}
			}
			if unaryOK {
				start := i
				i++ // skip sign
				i = scanTDSSQLNumericTail(sql, i)
				toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i], start: start, end: i})
				continue
			}
		}
		if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9') {
			start := i
			i = scanTDSSQLNumericTail(sql, i)
			// If immediately followed by identifier characters (e.g. 2026_12_27 or 0x1a),
			// keep scanning as a normal word token.
			for i < n {
				ch := sql[i]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '@' || ch == '#' || ch == '$' || ch == '.' {
					i++
					continue
				}
				break
			}
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i], start: start, end: i})
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '@' || c == '#' || c == '$' || c == '.' {
			start := i
			i++
			for i < n {
				ch := sql[i]
				if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '@' || ch == '#' || ch == '$' || ch == '.' {
					i++
					continue
				}
				break
			}
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i], start: start, end: i})
			continue
		}
		toks = append(toks, tdsSQLTok{kind: tdsSQLTokPunct, text: sql[i : i+1], start: i, end: i + 1})
		i++
	}
	return toks, len(toks) > 0
}

// scanTDSSQLNumericTail consumes digits, an optional decimal fraction, and an
// optional scientific-notation exponent ([eE][+-]?[0-9]+) starting at pos.
func scanTDSSQLNumericTail(sql string, pos int) int {
	n := len(sql)
	i := pos
	for i < n && sql[i] >= '0' && sql[i] <= '9' {
		i++
	}
	if i < n && sql[i] == '.' {
		i++
		for i < n && sql[i] >= '0' && sql[i] <= '9' {
			i++
		}
	}
	if i < n && (sql[i] == 'e' || sql[i] == 'E') {
		j := i + 1
		if j < n && (sql[j] == '+' || sql[j] == '-') {
			j++
		}
		expStart := j
		for j < n && sql[j] >= '0' && sql[j] <= '9' {
			j++
		}
		isIdentAfter := j < n && ((sql[j] >= 'a' && sql[j] <= 'z') || (sql[j] >= 'A' && sql[j] <= 'Z') || sql[j] == '_')
		if j > expStart && !isIdentAfter {
			i = j
		}
	}
	return i
}

// isTDSSQLNumericLiteral reports whether s is a plain, signed, decimal, or
// scientific-notation SQL numeric literal (e.g. 42, -0.003, 9.5e-05).
func isTDSSQLNumericLiteral(s string) bool {
	if isPlainNumericWord(s) {
		return true
	}
	if len(s) == 0 || len(s) > 40 {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		i = 1
		if i >= len(s) {
			return false
		}
	}
	mantDigits := 0
	dots := 0
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			mantDigits++
			i++
		} else if c == '.' && dots == 0 {
			dots++
			i++
		} else {
			break
		}
	}
	if mantDigits == 0 {
		return false
	}
	if i == len(s) {
		return true
	}
	if s[i] != 'e' && s[i] != 'E' {
		return false
	}
	i++
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	expDigits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		expDigits++
		i++
	}
	return expDigits > 0 && i == len(s)
}

func stripTDSSQLQuotes(s string) string {
	if len(s) >= 2 && ((s[0] == '[' && s[len(s)-1] == ']') || (s[0] == '"' && s[len(s)-1] == '"')) {
		return s[1 : len(s)-1]
	}
	return s
}

func cleanTDSSQLIdent(s string) string {
	s = stripTDSSQLQuotes(strings.TrimSpace(s))
	if dot := strings.LastIndexByte(s, '.'); dot >= 0 && dot+1 < len(s) {
		s = stripTDSSQLQuotes(strings.TrimSpace(s[dot+1:]))
	}
	return s
}

func isTDSSQLKeyword(s string) bool {
	if len(s) == 0 || s[0] == '[' || s[0] == '"' || s[0] == '@' {
		return false
	}
	switch strings.ToUpper(s) {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "INTO", "FROM", "WHERE",
		"SET", "VALUES", "AND", "OR", "NOT", "IN", "IS", "NULL", "AS", "ON", "JOIN",
		"LEFT", "RIGHT", "INNER", "OUTER", "CROSS", "FULL", "GROUP", "ORDER", "BY",
		"HAVING", "ASC", "DESC", "TOP", "DISTINCT", "UNION", "ALL", "EXEC", "EXECUTE",
		"BEGIN", "COMMIT", "ROLLBACK", "SAVE", "TRAN", "TRANSACTION", "OUTPUT",
		"CREATE", "DROP", "ALTER", "TRUNCATE", "TABLE", "INDEX", "VIEW", "CASE",
		"WHEN", "THEN", "ELSE", "END", "EXISTS", "BETWEEN", "LIKE", "OFFSET", "FETCH",
		"NEXT", "ROWS", "ONLY", "FOR", "WITH", "OPTION", "USE", "DEFAULT", "DECLARE",
		"RETURN", "IF", "WHILE", "GOTO", "TRY", "CATCH":
		return true
	}
	return false
}

func isTDSPositionalParamName(name string) bool {
	if name == "" {
		return true
	}
	low := strings.ToLower(name)
	if isAllASCIIDigits(low) {
		return true
	}
	for _, prefix := range []string{"p", "param", "arg", "tds_param_", "p__linq__", "sequelize_"} {
		if strings.HasPrefix(low, prefix) && len(low) > len(prefix) && isAllASCIIDigits(low[len(prefix):]) {
			return true
		}
	}
	return low == "tds_sql_number"
}

// parseTDSParamDeclNames extracts ordered parameter names (without leading '@')
// from an MS-TDS @params declaration string such as "@P0 nvarchar(8), @P1 int"
// so drivers that omit wire parameter names still map to SQL column names.
func parseTDSParamDeclNames(decl string) []string {
	var names []string
	depth := 0
	start := 0
	flush := func(seg string) {
		seg = strings.TrimSpace(seg)
		if !strings.HasPrefix(seg, "@") {
			return
		}
		end := 1
		for end < len(seg) {
			c := seg[end]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' || c == '#' {
				end++
				continue
			}
			break
		}
		if end > 1 {
			names = append(names, seg[1:end])
		}
	}
	for i := 0; i < len(decl); i++ {
		switch decl[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				flush(decl[start:i])
				start = i + 1
			}
		}
	}
	if start < len(decl) {
		flush(decl[start:])
	}
	return names
}

// extractTDSExecSpExecuteSQLInnerSQLTokens recognizes a single-statement
// EXEC[UTE] [db.][schema.]sp_executesql [@stmt =] N'...' batch and returns
// the unescaped inner SQL text, the token index of the inner SQL literal, and
// ok=true. Compound batches with any trailing statement after ';' return
// ok=false so trailing writes are never misclassified as reads.
func extractTDSExecSpExecuteSQLInnerSQLTokens(toks []tdsSQLTok) (innerSQL string, stmtTokIdx int, ok bool) {
	n := len(toks)
	if n < 3 || toks[0].kind != tdsSQLTokWord ||
		(!strings.EqualFold(toks[0].text, "EXEC") && !strings.EqualFold(toks[0].text, "EXECUTE")) {
		return "", -1, false
	}
	idx := 1
	var procBuf strings.Builder
	for idx < n && toks[idx].kind == tdsSQLTokWord && !strings.HasPrefix(toks[idx].text, "@") {
		procBuf.WriteString(toks[idx].text)
		idx++
	}
	if procBuf.Len() == 0 {
		return "", -1, false
	}
	parts := strings.Split(procBuf.String(), ".")
	if len(parts) > 3 || !strings.EqualFold(stripTDSSQLQuotes(strings.TrimSpace(parts[len(parts)-1])), "sp_executesql") {
		return "", -1, false
	}
	if idx+1 < n && toks[idx].kind == tdsSQLTokWord &&
		(strings.EqualFold(toks[idx].text, "@stmt") || strings.EqualFold(toks[idx].text, "@statement")) &&
		toks[idx+1].kind == tdsSQLTokPunct && toks[idx+1].text == "=" {
		idx += 2
	}
	if idx >= n || toks[idx].kind != tdsSQLTokString {
		return "", -1, false
	}
	seenSemi := false
	for k := idx + 1; k < n; k++ {
		if toks[k].kind == tdsSQLTokPunct && toks[k].text == ";" {
			seenSemi = true
			continue
		}
		if seenSemi {
			return "", -1, false
		}
	}
	return toks[idx].text, idx, true
}

func extractTDSExecSpExecuteSQLInnerSQL(sqlText string) (string, bool) {
	toks, ok := tokenizeTDSSQL(sqlText)
	if !ok {
		return "", false
	}
	inner, _, okInner := extractTDSExecSpExecuteSQLInnerSQLTokens(toks)
	return inner, okInner
}

// extractTDSSQLParamColumnMap maps positional parameter names (e.g. "p4" ->
// "duration_ms") and inline SQL literal token indices to their real SQL column
// names from INSERT (...) VALUES (...) and col <op> val clauses.
func extractTDSSQLParamColumnMap(toks []tdsSQLTok) (paramCols map[string]string, tokCols map[int]string) {
	return extractTDSSQLParamColumnMapDepth(toks, 0)
}

func extractTDSSQLParamColumnMapDepth(toks []tdsSQLTok, depth int) (paramCols map[string]string, tokCols map[int]string) {
	recordTarget := func(col string, tokIdx int) {
		if col == "" || tokIdx < 0 || tokIdx >= len(toks) {
			return
		}
		t := toks[tokIdx]
		if t.kind == tdsSQLTokWord && strings.HasPrefix(t.text, "@") && len(t.text) > 1 {
			key := strings.ToLower(t.text[1:])
			if paramCols == nil {
				paramCols = make(map[string]string, 8)
			}
			if _, exists := paramCols[key]; !exists {
				paramCols[key] = col
			}
			return
		}
		if t.kind == tdsSQLTokString || (t.kind == tdsSQLTokWord && isPlainNumericWord(t.text)) {
			if tokCols == nil {
				tokCols = make(map[int]string, 8)
			}
			if _, exists := tokCols[tokIdx]; !exists {
				tokCols[tokIdx] = col
			}
		}
	}

	n := len(toks)
	// Pass 1: INSERT [INTO] tbl (col1, col2,...) [OUTPUT...] VALUES (v1, v2,...),...
	for i := 0; i < n; i++ {
		if toks[i].kind != tdsSQLTokWord || !strings.EqualFold(toks[i].text, "INSERT") {
			continue
		}
		j := i + 1
		if j < n && toks[j].kind == tdsSQLTokWord && strings.EqualFold(toks[j].text, "INTO") {
			j++
		}
		// Skip table identifier (possibly schema/db-qualified: [dbo].[tbl]).
		for j < n && (toks[j].kind != tdsSQLTokPunct || toks[j].text != "(") &&
			(toks[j].kind != tdsSQLTokWord || !strings.EqualFold(toks[j].text, "VALUES")) {
			j++
		}
		if j >= n || toks[j].kind != tdsSQLTokPunct || toks[j].text != "(" {
			continue
		}
		// Collect column list inside (...).
		j++
		var cols []string
		for j < n && (toks[j].kind != tdsSQLTokPunct || toks[j].text != ")") {
			if toks[j].kind == tdsSQLTokWord {
				cols = append(cols, cleanTDSSQLIdent(toks[j].text))
			}
			j++
		}
		if j >= n || len(cols) == 0 {
			continue
		}
		j++ // skip ')'
		// Find VALUES (allowing arbitrarily wide OUTPUT INSERTED... clauses),
		// stopping only at a statement boundary ';' or another INSERT.
		valPos := -1
		for k := j; k < n; k++ {
			if toks[k].kind == tdsSQLTokPunct && toks[k].text == ";" {
				break
			}
			if toks[k].kind == tdsSQLTokWord && strings.EqualFold(toks[k].text, "INSERT") {
				break
			}
			if toks[k].kind == tdsSQLTokWord && strings.EqualFold(toks[k].text, "VALUES") {
				valPos = k + 1
				break
			}
		}
		if valPos < 0 {
			continue
		}
		// Walk one or more value tuples: (v1, v2,...), (v1, v2,...)
		p := valPos
		for p < n && toks[p].kind == tdsSQLTokPunct && toks[p].text == "(" {
			p++
			colIdx := 0
			itemStart := p
			depth := 0
			for p < n {
				if toks[p].kind == tdsSQLTokPunct && toks[p].text == "(" {
					depth++
					p++
					continue
				}
				if toks[p].kind == tdsSQLTokPunct && toks[p].text == ")" {
					if depth == 0 {
						if colIdx < len(cols) {
							if p == itemStart+1 {
								recordTarget(cols[colIdx], itemStart)
							} else if p == itemStart+2 && toks[itemStart].kind == tdsSQLTokPunct && (toks[itemStart].text == "-" || toks[itemStart].text == "+") {
								recordTarget(cols[colIdx], itemStart+1)
							}
						}
						p++
						break
					}
					depth--
					p++
					continue
				}
				if depth == 0 && toks[p].kind == tdsSQLTokPunct && toks[p].text == "," {
					if colIdx < len(cols) {
						if p == itemStart+1 {
							recordTarget(cols[colIdx], itemStart)
						} else if p == itemStart+2 && toks[itemStart].kind == tdsSQLTokPunct && (toks[itemStart].text == "-" || toks[itemStart].text == "+") {
							recordTarget(cols[colIdx], itemStart+1)
						}
					}
					colIdx++
					p++
					itemStart = p
					continue
				}
				p++
			}
			if p < n && toks[p].kind == tdsSQLTokPunct && toks[p].text == "," {
				p++
				continue
			}
			break
		}
	}

	// Pass 1b: MERGE... USING (VALUES (...),...) [AS] alias (col1, col2,...)
	for i := 0; i+5 < n; i++ {
		if toks[i].kind != tdsSQLTokWord || !strings.EqualFold(toks[i].text, "USING") {
			continue
		}
		if toks[i+1].kind != tdsSQLTokPunct || toks[i+1].text != "(" {
			continue
		}
		if toks[i+2].kind != tdsSQLTokWord || !strings.EqualFold(toks[i+2].text, "VALUES") {
			continue
		}
		// Find matching ')' for USING (...).
		depth := 0
		usingClose := -1
		for k := i + 1; k < n; k++ {
			if toks[k].kind == tdsSQLTokPunct && toks[k].text == "(" {
				depth++
			} else if toks[k].kind == tdsSQLTokPunct && toks[k].text == ")" {
				depth--
				if depth == 0 {
					usingClose = k
					break
				}
			}
		}
		if usingClose < 0 {
			continue
		}
		// Expect [AS] alias (col0, col1,...).
		p := usingClose + 1
		if p < n && toks[p].kind == tdsSQLTokWord && strings.EqualFold(toks[p].text, "AS") {
			p++
		}
		if p >= n || toks[p].kind != tdsSQLTokWord {
			continue
		}
		p++ // alias
		if p >= n || toks[p].kind != tdsSQLTokPunct || toks[p].text != "(" {
			continue
		}
		p++
		var cols []string
		for p < n {
			if toks[p].kind == tdsSQLTokPunct && toks[p].text == ")" {
				break
			}
			if toks[p].kind == tdsSQLTokWord {
				cols = append(cols, cleanTDSSQLIdent(toks[p].text))
			}
			p++
		}
		if len(cols) == 0 {
			continue
		}
		// Walk each tuple (...) inside USING (VALUES...).
		vp := i + 3
		for vp < usingClose {
			if toks[vp].kind != tdsSQLTokPunct || toks[vp].text != "(" {
				vp++
				continue
			}
			vp++
			colIdx := 0
			itemStart := vp
			tdepth := 0
			for vp < usingClose {
				if toks[vp].kind == tdsSQLTokPunct && toks[vp].text == "(" {
					tdepth++
					vp++
					continue
				}
				if toks[vp].kind == tdsSQLTokPunct && toks[vp].text == ")" {
					if tdepth == 0 {
						if colIdx < len(cols) {
							if vp == itemStart+1 {
								recordTarget(cols[colIdx], itemStart)
							} else if vp == itemStart+2 && toks[itemStart].kind == tdsSQLTokPunct && (toks[itemStart].text == "-" || toks[itemStart].text == "+") {
								recordTarget(cols[colIdx], itemStart+1)
							}
						}
						vp++
						break
					}
					tdepth--
					vp++
					continue
				}
				if tdepth == 0 && toks[vp].kind == tdsSQLTokPunct && toks[vp].text == "," {
					if colIdx < len(cols) {
						if vp == itemStart+1 {
							recordTarget(cols[colIdx], itemStart)
						} else if vp == itemStart+2 && toks[itemStart].kind == tdsSQLTokPunct && (toks[itemStart].text == "-" || toks[itemStart].text == "+") {
							recordTarget(cols[colIdx], itemStart+1)
						}
					}
					colIdx++
					vp++
					itemStart = vp
					continue
				}
				vp++
			}
		}
	}

	// Pass 2: col <op> val (UPDATE SET col = @p1, col = col +/- @p1, WHERE col >= @p2, col LIKE @p3)
	// and EXEC named args (@name = val, @name = @p1 when @name is non-positional).
	for i := 0; i+2 < n; i++ {
		lhs := toks[i]
		if lhs.kind != tdsSQLTokWord || isTDSSQLKeyword(lhs.text) || isPlainNumericWord(lhs.text) {
			continue
		}
		if strings.HasPrefix(lhs.text, "@") {
			if len(lhs.text) > 1 && toks[i+1].kind == tdsSQLTokPunct && toks[i+1].text == "=" {
				argName := lhs.text[1:]
				if !isTDSPositionalParamName(argName) {
					valIdx := i + 2
					if valIdx+1 < n && toks[valIdx].kind == tdsSQLTokPunct && (toks[valIdx].text == "-" || toks[valIdx].text == "+") {
						valIdx++
					}
					recordTarget(argName, valIdx)
				}
			}
			continue
		}
		opIdx := i + 1
		rhsIdx := -1
		isEq := false
		if toks[opIdx].kind == tdsSQLTokPunct {
			op := toks[opIdx].text
			if op == "=" || op == "<" || op == ">" {
				rhsIdx = opIdx + 1
				// Handle two-char operators <=, >=, <>, !=.
				if rhsIdx < n && toks[rhsIdx].kind == tdsSQLTokPunct &&
					(toks[rhsIdx].text == "=" || toks[rhsIdx].text == ">") {
					rhsIdx++
				} else if op == "=" {
					isEq = true
				}
			} else if op == "!" && opIdx+1 < n && toks[opIdx+1].kind == tdsSQLTokPunct && toks[opIdx+1].text == "=" {
				rhsIdx = opIdx + 2
			}
		} else if toks[opIdx].kind == tdsSQLTokWord && strings.EqualFold(toks[opIdx].text, "LIKE") {
			rhsIdx = opIdx + 1
		}
		if rhsIdx > 0 && rhsIdx < n {
			lhsCol := cleanTDSSQLIdent(lhs.text)
			valIdx := rhsIdx
			if valIdx+1 < n && toks[valIdx].kind == tdsSQLTokPunct && (toks[valIdx].text == "-" || toks[valIdx].text == "+") {
				valIdx++
			}
			recordTarget(lhsCol, valIdx)
			if isEq && rhsIdx+2 < n && toks[rhsIdx].kind == tdsSQLTokWord &&
				strings.EqualFold(cleanTDSSQLIdent(toks[rhsIdx].text), lhsCol) &&
				toks[rhsIdx+1].kind == tdsSQLTokPunct &&
				(toks[rhsIdx+1].text == "+" || toks[rhsIdx+1].text == "-") {
				recordTarget(lhsCol, rhsIdx+2)
			}
		}
	}

	// Pass 3: YEAR/MONTH/DAY(col) <op> val and DATEPART(part, col) <op> val -> calendar field name.
	for i := 0; i+4 < n; i++ {
		if toks[i].kind != tdsSQLTokWord {
			continue
		}
		fn := strings.ToUpper(toks[i].text)
		calField := ""
		switch fn {
		case "YEAR":
			calField = "year"
		case "MONTH":
			calField = "month"
		case "DAY":
			calField = "day"
		case "DATEPART":
			if i+2 < n && toks[i+1].kind == tdsSQLTokPunct && toks[i+1].text == "(" && toks[i+2].kind == tdsSQLTokWord {
				switch strings.ToLower(toks[i+2].text) {
				case "year", "yy", "yyyy":
					calField = "year"
				case "quarter", "qq", "q":
					calField = "quarter"
				case "month", "mm", "m":
					calField = "month"
				case "day", "dd", "d":
					calField = "day"
				case "week", "wk", "ww":
					calField = "week"
				case "weekday", "dw", "w":
					calField = "weekday"
				case "hour", "hh":
					calField = "hour"
				case "minute", "mi", "n":
					calField = "minute"
				}
			}
		}
		if calField == "" || toks[i+1].kind != tdsSQLTokPunct || toks[i+1].text != "(" {
			continue
		}
		depth := 0
		closeIdx := -1
		for k := i + 1; k < n && k < i+24; k++ {
			if toks[k].kind == tdsSQLTokPunct && toks[k].text == "(" {
				depth++
			} else if toks[k].kind == tdsSQLTokPunct && toks[k].text == ")" {
				depth--
				if depth == 0 {
					closeIdx = k
					break
				}
			}
		}
		if closeIdx < 0 {
			continue
		}
		opIdx := closeIdx + 1
		// Skip extra wrapping ')' parentheses (e.g. EF6 (DATEPART(month, col)) = @p__linq__0).
		for opIdx < n && toks[opIdx].kind == tdsSQLTokPunct && toks[opIdx].text == ")" {
			opIdx++
		}
		if opIdx+1 >= n {
			continue
		}
		rhsIdx := -1
		if toks[opIdx].kind == tdsSQLTokPunct {
			op := toks[opIdx].text
			if op == "=" || op == "<" || op == ">" {
				rhsIdx = opIdx + 1
				if rhsIdx < n && toks[rhsIdx].kind == tdsSQLTokPunct &&
					(toks[rhsIdx].text == "=" || toks[rhsIdx].text == ">") {
					rhsIdx++
				}
			} else if op == "!" && opIdx+1 < n && toks[opIdx+1].kind == tdsSQLTokPunct && toks[opIdx+1].text == "=" {
				rhsIdx = opIdx + 2
			}
		}
		if rhsIdx > 0 && rhsIdx < n {
			recordTarget(calField, rhsIdx)
		}
	}

	// Pass 4: TOP/LIMIT/OFFSET/FETCH page bounds always carry their clause name
	// so changed page sizes/offsets are never treated as unnamed plain numbers.
	for i := 0; i+1 < n; i++ {
		if toks[i].kind != tdsSQLTokWord {
			continue
		}
		switch strings.ToUpper(toks[i].text) {
		case "TOP":
			if toks[i+1].kind == tdsSQLTokPunct && toks[i+1].text == "(" && i+2 < n {
				recordTarget("top", i+2)
			} else {
				recordTarget("top", i+1)
			}
		case "LIMIT":
			recordTarget("limit", i+1)
		case "OFFSET":
			recordTarget("offset", i+1)
		case "FETCH":
			if i+2 < n && toks[i+1].kind == tdsSQLTokWord &&
				(strings.EqualFold(toks[i+1].text, "NEXT") || strings.EqualFold(toks[i+1].text, "FIRST")) {
				recordTarget("fetch", i+2)
			}
		}
	}

	// Pass 5: EXEC[UTE] [schema.]sp_executesql N'<inner SQL>', N'@0...', @0 = val,...
	// Propagate inner SQL column and page-bound mappings onto outer arguments.
	if depth < 2 {
		if innerSQL, stmtTokIdx, okInner := extractTDSExecSpExecuteSQLInnerSQLTokens(toks); okInner {
			if innerToks, okIT := tokenizeTDSSQL(innerSQL); okIT {
				innerParamCols, _ := extractTDSSQLParamColumnMapDepth(innerToks, depth+1)
				if len(innerParamCols) > 0 {
					var declNames []string
					argStart := stmtTokIdx + 1
					if argStart < n && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
						argStart++
						pIdx := argStart
						if pIdx+1 < n && toks[pIdx].kind == tdsSQLTokWord &&
							(strings.EqualFold(toks[pIdx].text, "@params") || strings.EqualFold(toks[pIdx].text, "@parameters")) &&
							toks[pIdx+1].kind == tdsSQLTokPunct && toks[pIdx+1].text == "=" {
							pIdx += 2
						}
						if pIdx < n && toks[pIdx].kind == tdsSQLTokString {
							declNames = parseTDSParamDeclNames(toks[pIdx].text)
							argStart = pIdx + 1
							if argStart < n && toks[argStart].kind == tdsSQLTokPunct && toks[argStart].text == "," {
								argStart++
							}
						}
					}
					posIdx := 0
					for k := argStart; k < n; {
						if toks[k].kind == tdsSQLTokPunct && (toks[k].text == "," || toks[k].text == ";") {
							k++
							continue
						}
						if k+2 < n && toks[k].kind == tdsSQLTokWord && strings.HasPrefix(toks[k].text, "@") && len(toks[k].text) > 1 &&
							toks[k+1].kind == tdsSQLTokPunct && toks[k+1].text == "=" {
							pKey := strings.ToLower(toks[k].text[1:])
							valIdx := k + 2
							if valIdx+1 < n && toks[valIdx].kind == tdsSQLTokPunct && (toks[valIdx].text == "-" || toks[valIdx].text == "+") {
								valIdx++
							}
							if col := innerParamCols[pKey]; col != "" {
								recordTarget(col, valIdx)
							}
							k = valIdx + 1
							for k < n && (toks[k].kind != tdsSQLTokPunct || (toks[k].text != "," && toks[k].text != ";")) {
								k++
							}
							posIdx++
							continue
						}
						if posIdx < len(declNames) {
							valIdx := k
							if valIdx+1 < n && toks[valIdx].kind == tdsSQLTokPunct && (toks[valIdx].text == "-" || toks[valIdx].text == "+") {
								valIdx++
							}
							if col := innerParamCols[strings.ToLower(declNames[posIdx])]; col != "" {
								recordTarget(col, valIdx)
							}
						}
						posIdx++
						for k < n && (toks[k].kind != tdsSQLTokPunct || (toks[k].text != "," && toks[k].text != ";")) {
							k++
						}
					}
				}
			}
		}
	}
	return paramCols, tokCols
}

// hasAppMadeHexSuffix reports whether two identifiers share a common prefix of
// at least 4 characters and differ solely in an equal-length 8..32 hex suffix
// containing both digits and hex letters (e.g. EFCore.BulkExtensions temp
// tables ItemTemp1a2b3c4d -> ItemTemp9e8f7a6b).
func hasAppMadeHexSuffix(recIdent, liveIdent string, opts dynamicval.Options) bool {
	if len(recIdent) != len(liveIdent) || len(recIdent) < 12 {
		return false
	}
	isKnown := func(v string) bool {
		return (opts.IsKnownValue != nil && opts.IsKnownValue(v)) ||
			(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(v)) ||
			(opts.SeenClear != nil && opts.SeenClear(v))
	}
	if isKnown(recIdent) || isKnown(liveIdent) {
		return false
	}
	// Find longest common prefix where remaining suffix is 8..32 hex chars.
	cp := 0
	for cp < len(recIdent) && recIdent[cp] == liveIdent[cp] {
		cp++
	}
	isHex := func(c byte) bool {
		return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
	}
	isMixedHex := func(s string) bool {
		if len(s) < 8 || len(s) > 32 {
			return false
		}
		hasDig, hasLet := false, false
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= '0' && c <= '9' {
				hasDig = true
			} else if (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') {
				hasLet = true
			} else {
				return false
			}
		}
		return hasDig && hasLet
	}
	// Allow stepping back over shared leading hex digits of the random suffix.
	for cut := cp; cut >= 4; cut-- {
		if cut < len(recIdent) && !isHex(recIdent[cut]) {
			break
		}
		rSuf, lSuf := recIdent[cut:], liveIdent[cut:]
		if len(rSuf) > 32 {
			break
		}
		if isMixedHex(rSuf) && isMixedHex(lSuf) && !isKnown(rSuf) && !isKnown(lSuf) {
			return true
		}
	}
	return false
}

// isTDSPrefixedRandomCodePair reports whether recVal and liveVal share the
// exact same separator-bounded prefix and both end in a 5- or 6-digit numeric
// code (e.g. ORD-482913 -> ORD-771204) that is not known from the recording or
// inbound request. Short 1..4 digit suffixes (payer-01 -> payer-02) and
// differing prefixes (payer-01 -> other-02) return false and stay refused.
func isTDSPrefixedRandomCodePair(recVal, liveVal string, opts dynamicval.Options) bool {
	rSep := strings.LastIndexAny(recVal, "-_:")
	lSep := strings.LastIndexAny(liveVal, "-_:")
	if rSep <= 0 || rSep != lSep || recVal[:rSep+1] != liveVal[:lSep+1] {
		return false
	}
	rSuf, lSuf := recVal[rSep+1:], liveVal[lSep+1:]
	if len(rSuf) < 5 || len(rSuf) > 6 || len(lSuf) < 5 || len(lSuf) > 6 {
		return false
	}
	if !isAllASCIIDigits(rSuf) || !isAllASCIIDigits(lSuf) {
		return false
	}
	isKnown := (opts.IsKnownValue != nil && (opts.IsKnownValue(recVal) || opts.IsKnownValue(liveVal))) ||
		(opts.IsKnownRecordedValue != nil && opts.IsKnownRecordedValue(liveVal)) ||
		(opts.SeenClear != nil && opts.SeenClear(liveVal))
	return !isKnown
}

// extractTDSPreparedParamCols extracts ordered SQL column names for each bound
// parameter of an MS-TDS sp_prepare (ProcID 11) or sp_prepexec (ProcID 13)
// request by combining the @params declaration with the SQL statement's
// INSERT/UPDATE/WHERE column map. Parameters whose column cannot be determined
// carry "" so callers fail closed on changed plain numbers.
func extractTDSPreparedParamCols(raw []byte) ([]string, bool) {
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok || pktType != 0x03 {
		return nil, false
	}
	rpc, okRPC := parseTDSRPCRequest(payload)
	if !okRPC || (rpc.procID != 11 && rpc.procID != 13) {
		return nil, false
	}
	if len(rpc.params) < 3 || rpc.params[2].isNull {
		return nil, false
	}
	var declNames []string
	if !rpc.params[1].isNull {
		declNames = parseTDSParamDeclNames(rpc.params[1].val)
	}
	stmtToks, okTok := tokenizeTDSSQL(rpc.params[2].val)
	var paramCols map[string]string
	if okTok {
		paramCols, _ = extractTDSSQLParamColumnMap(stmtToks)
		if len(declNames) == 0 {
			seen := make(map[string]struct{}, 8)
			for _, tok := range stmtToks {
				if tok.kind == tdsSQLTokWord && strings.HasPrefix(tok.text, "@") && len(tok.text) > 1 {
					name := tok.text[1:]
					low := strings.ToLower(name)
					if _, dup := seen[low]; !dup {
						seen[low] = struct{}{}
						declNames = append(declNames, name)
					}
				}
			}
		}
	}
	if len(declNames) == 0 {
		return nil, true
	}
	cols := make([]string, len(declNames))
	for i, dn := range declNames {
		if col := paramCols[strings.ToLower(dn)]; col != "" {
			cols[i] = col
		} else if !isTDSPositionalParamName(dn) {
			cols[i] = dn
		}
	}
	return cols, true
}

func matchTDSParamOrNumber(sess *dynamicMatchSession, fieldName, recVal, liveVal string, hasRealCol, hasSQLText bool) genericMatchVerdict {
	if hasSQLText && !hasRealCol && isTDSSQLNumericLiteral(recVal) && isTDSSQLNumericLiteral(liveVal) &&
		isUnnamedPlainNumberAllowed(sess, recVal, liveVal) {
		sess.usedUnnamedPlainNumber = true
		sess.noteBareReceiptScalarDiff(fieldName, recVal, liveVal)
		return sess.markUnclear(fieldName, "tds_unnamed_num")
	}
	v := matchTDSBoundParamValue(sess, fieldName, recVal, liveVal)
	if v.isRefused() && hasSQLText && hasRealCol &&
		len(recVal) > 1 && len(liveVal) > 1 && recVal[0] == '-' && liveVal[0] == '-' &&
		isTDSSQLNumericLiteral(recVal) && isTDSSQLNumericLiteral(liveVal) {
		// Same-sign negative SQL literals (e.g. duration_ms -12 -> -15): check
		// unsigned magnitude so duration columns keep matching while non-dynamic
		// columns (e.g. amount -500 -> -999) remain refused.
		if uv := matchTDSBoundParamValue(sess, fieldName, recVal[1:], liveVal[1:]); !uv.isRefused() {
			return uv
		}
	}
	if v.isRefused() && v.fromUnclearWrite && isTDSPrefixedRandomCodePair(recVal, liveVal, sess.opts) {
		sess.noteBareReceiptScalarDiff(fieldName, recVal, liveVal)
		return sess.markUnclear(fieldName, "prefixed_random_code_unclear")
	}
	if v.isRefused() && hasSQLText && isTDSSQLNumericLiteral(recVal) && isTDSSQLNumericLiteral(liveVal) {
		sess.usedUnnamedPlainNumber = true
	}
	return v
}

func matchTDSSQLStatementWithHook(sess *dynamicMatchSession, recSQL, liveSQL, hookSQL string) genericMatchVerdict {
	if recSQL == liveSQL {
		sess.noteEqualLeaf("tds_sql", liveSQL)
		return sameVerdict()
	}
	rToks, okR := tokenizeTDSSQL(recSQL)
	lToks, okL := tokenizeTDSSQL(liveSQL)
	var hookToks []tdsSQLTok
	if hookSQL != "" && hookSQL != liveSQL {
		if ht, okHook := tokenizeTDSSQL(hookSQL); okHook && len(ht) == len(lToks) {
			hookToks = ht
		}
	}
	if okR && okL {
		if len(rToks) != len(lToks) {
			// Both sides parsed as valid T-SQL with different token counts
			// (e.g. different SELECT clauses, tables, or WHERE predicates).
			// Refuse instead of falling through to line-level token_count_unclear.
			return refuseGeneric(reasonCommand, "tds_sql")
		}
		_, tokCols := extractTDSSQLParamColumnMap(lToks)
		var inLitEqual map[int]bool
		if sess.tdsReadCommand {
			inLitEqual = collectTDSSQLInLiteralEqualIdxs(rToks, lToks)
		}
		// Pass 1: verify all fixed SQL structure (token kinds, punctuation,
		// keywords, table/column/object identifiers) BEFORE judging any string
		// literal, timestamp, UUID, or numeric value.
		var valueIdxs []int
		for i := range rToks {
			if sess.canceled() {
				return genericMatchVerdict{}
			}
			rt, lt := rToks[i], lToks[i]
			if rt.kind != lt.kind {
				return refuseGeneric(reasonKeyMismatch, "tds_sql")
			}
			if rt.text == lt.text || inLitEqual[i] {
				if rt.kind != tdsSQLTokPunct {
					sess.noteEqualLeaf("tds_sql", lt.text)
				}
				continue
			}
			switch rt.kind {
			case tdsSQLTokPunct:
				return refuseGeneric(reasonKeyMismatch, "tds_sql")
			case tdsSQLTokString:
				valueIdxs = append(valueIdxs, i)
			case tdsSQLTokWord:
				if strings.EqualFold(rt.text, lt.text) {
					sess.noteEqualLeaf("tds_sql", lt.text)
					continue
				}
				if isTDSSQLNumericLiteral(rt.text) && isTDSSQLNumericLiteral(lt.text) {
					valueIdxs = append(valueIdxs, i)
					continue
				}
				if isTDSSQLKeyword(rt.text) || isTDSSQLKeyword(lt.text) {
					return refuseGeneric(reasonCommand, "tds_sql_keyword")
				}
				// USE [db] database name change alone never refuses.
				if i >= 1 && rToks[i-1].kind == tdsSQLTokWord && strings.EqualFold(rToks[i-1].text, "USE") {
					sess.markUnclear("sql_database", "sql_database_rename")
					continue
				}
				// Leading database qualifier in 3-part name: [db].[schema].[tbl] or [db]..[tbl].
				if i+3 < len(rToks) && rToks[i+1].text == "." && lToks[i+1].text == "." &&
					(rToks[i+2].text == "." || (i+4 < len(rToks) && rToks[i+3].text == "." && lToks[i+3].text == ".")) {
					sess.markUnclear("sql_database", "sql_database_rename")
					continue
				}
				// SAVE TRAN[SACTION] / ROLLBACK TRAN[SACTION] <savepoint>.
				if i >= 2 && rToks[i-2].kind == tdsSQLTokWord && rToks[i-1].kind == tdsSQLTokWord &&
					(strings.EqualFold(rToks[i-2].text, "SAVE") || strings.EqualFold(rToks[i-2].text, "ROLLBACK")) &&
					(strings.EqualFold(rToks[i-1].text, "TRAN") || strings.EqualFold(rToks[i-1].text, "TRANSACTION")) {
					rSP := stripTDSSQLQuotes(rt.text)
					lSP := stripTDSSQLQuotes(lt.text)
					sv, _, _ := dynamicval.MatchFieldValueVerdict("savepoint", rSP, lSP, sess.opts)
					if sv == dynamicval.VerdictDifferent {
						return refuseGeneric(reasonDynamicVal, "savepoint")
					}
					if sv == dynamicval.VerdictUnclear {
						sess.markUnclear("savepoint", "tds_savepoint_name")
					} else {
						sess.usedDyn = true
						sess.dynCount++
					}
					continue
				}
				// Table / object identifiers: ask shared table-name judge.
				rIdent := stripTDSSQLQuotes(rt.text)
				lIdent := stripTDSSQLQuotes(lt.text)
				// Unbracketed 3-part name: shop.dbo.request_log -> shop_ci.dbo.request_log.
				if strings.Count(rIdent, ".") == 2 && strings.Count(lIdent, ".") == 2 {
					rDot := strings.IndexByte(rIdent, '.')
					lDot := strings.IndexByte(lIdent, '.')
					rRest, lRest := rIdent[rDot+1:], lIdent[lDot+1:]
					if strings.EqualFold(rRest, lRest) {
						sess.markUnclear("sql_database", "sql_database_rename")
						continue
					}
					sess.markUnclear("sql_database", "sql_database_rename")
					rIdent, lIdent = rRest, lRest
				}
				tOpts := sess.opts
				tOpts.SQLName = true
				tv, _ := dynamicval.MatchTableNameVerdict(rIdent, lIdent, tOpts)
				switch tv {
				case dynamicval.VerdictDifferent:
					if hasAppMadeHexSuffix(rIdent, lIdent, sess.opts) {
						sess.markUnclear("tds_table_suffix", "table_hex_suffix_unclear")
						continue
					}
					return refuseGeneric(reasonCommand, "tds_sql_ident")
				case dynamicval.VerdictUnclear:
					sess.markUnclear("tds_sql_ident", "tds_table_name_unclear")
				default:
					sess.usedDyn = true
					sess.dynCount++
				}
			}
		}
		// Pass 2: judge literal string and numeric values only after every
		// fixed SQL word and identifier matched. For UPDATE/DELETE, check
		// WHERE-clause string keys BEFORE SET values so a changed WHERE key
		// always reports refusedTDSWhereKey even when a SET value also differs.
		isUpdateOrDelete, whereIdx := tdsSQLUpdateDeleteWhereIndex(rToks)
		spExecWhereIdxs := tdsExecSpExecuteSQLWhereIdxs(rToks, tokCols)
		if (isUpdateOrDelete && whereIdx >= 0) || len(spExecWhereIdxs) > 0 {
			for _, i := range valueIdxs {
				if sess.canceled() {
					return genericMatchVerdict{}
				}
				inWhere := (isUpdateOrDelete && whereIdx >= 0 && i > whereIdx) || spExecWhereIdxs[i]
				if !inWhere || rToks[i].kind != tdsSQLTokString {
					continue
				}
				rt, lt := rToks[i], lToks[i]
				rStr, lStr := unquoteTDSSQLString(rt.text), unquoteTDSSQLString(lt.text)
				col := tokCols[i]
				hasRealCol := col != ""
				if col == "" {
					col = "tds_sql_literal"
				}
				if rStr == lStr {
					sess.noteEqualLeaf(col, lStr)
					continue
				}
				hookLit := ""
				if len(hookToks) > i && hookToks[i].text != "" {
					hookLit = unquoteTDSSQLString(hookToks[i].text)
				}
				var v genericMatchVerdict
				if handled, rv := matchTDSHookedValue(sess, col, rStr, lStr, hookLit, true); handled {
					v = rv
				} else {
					v = matchTDSParamOrNumber(sess, col, rStr, lStr, hasRealCol, false)
				}
				if v.isRefused() {
					v.refusedTDSWhereKey = true
					return v
				}
				if isTDSWriteWhereKeyUnclearRefusal(sess, col, rStr, lStr, v) {
					rv := refuseGeneric(reasonDynamicVal, col)
					rv.refusedTDSWhereKey = true
					return rv
				}
			}
		}
		for _, i := range valueIdxs {
			if sess.canceled() {
				return genericMatchVerdict{}
			}
			rt, lt := rToks[i], lToks[i]
			if rt.kind == tdsSQLTokString {
				if (isUpdateOrDelete && whereIdx >= 0 && i > whereIdx) || spExecWhereIdxs[i] {
					continue
				}
				rStr, lStr := unquoteTDSSQLString(rt.text), unquoteTDSSQLString(lt.text)
				col := tokCols[i]
				hasRealCol := col != ""
				if col == "" {
					col = "tds_sql_literal"
				}
				if rStr == lStr {
					sess.noteEqualLeaf(col, lStr)
					continue
				}
				hookLit := ""
				if len(hookToks) > i && hookToks[i].text != "" {
					hookLit = unquoteTDSSQLString(hookToks[i].text)
				}
				if handled, rv := matchTDSHookedValue(sess, col, rStr, lStr, hookLit, !sess.strictWriteCommand || (isUpdateOrDelete && whereIdx >= 0 && i > whereIdx)); handled {
					if rv.isRefused() {
						return rv
					}
					continue
				}
				if v := matchTDSParamOrNumber(sess, col, rStr, lStr, hasRealCol, false); v.isRefused() {
					return v
				}
				continue
			}
			col := tokCols[i]
			hasRealCol := col != ""
			if col == "" {
				col = "tds_sql_number"
			}
			if v := matchTDSParamOrNumber(sess, col, rt.text, lt.text, hasRealCol, true); v.isRefused() {
				return v
			}
		}
		if sess.anyUnclear {
			return unclearVerdict(sess.unclearField)
		}
		return appMadeVerdict()
	}
	rNorm := normalizeTDSSQLForMatch(recSQL)
	lNorm := normalizeTDSSQLForMatch(liveSQL)
	rPrep := prepareGenericPayload([]byte(rNorm), false)
	lPrep := prepareGenericPayload([]byte(lNorm), false)
	return matchStructuredLinesPrepared(sess, rPrep.getLines(), lPrep.getLines())
}

func isTDSWriteWhereKeyUnclearRefusal(sess *dynamicMatchSession, col, recVal, liveVal string, v genericMatchVerdict) bool {
	if v.isRefused() || v.kind != verdictUnclear || recVal == liveVal {
		return false
	}
	if sess != nil && sess.inOpenTestOwn {
		allowOpen := !isStrictWriteRefusableValue(recVal, liveVal) ||
			(isAllASCIIDigits(recVal) && isAllASCIIDigits(liveVal) && len(recVal) >= 5 && len(liveVal) >= 5)
		if allowOpen {
			sess.noteOpenOwnUnclearDiff(col, recVal, liveVal)
			return false
		}
	}
	if sess != nil && sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(recVal) {
		return false
	}
	if isDateOrTimeShapePair(recVal, liveVal) {
		return false
	}
	recUUID := dynamicval.IsUUID(recVal) || isUUIDShapeToken(recVal)
	liveUUID := dynamicval.IsUUID(liveVal) || isUUIDShapeToken(liveVal)
	if recUUID && liveUUID {
		return false
	}
	if sess != nil && sess.bareReceiptScalarAdmitted(col, recVal, liveVal) {
		return false
	}
	return true
}

func tdsSQLUpdateDeleteWhereIndex(toks []tdsSQLTok) (isUpdateOrDelete bool, whereIdx int) {
	for i, tok := range toks {
		if tok.kind != tdsSQLTokWord {
			continue
		}
		if strings.EqualFold(tok.text, "UPDATE") || strings.EqualFold(tok.text, "DELETE") {
			isUpdateOrDelete = true
		} else if isUpdateOrDelete && strings.EqualFold(tok.text, "WHERE") {
			return true, i
		}
	}
	return isUpdateOrDelete, -1
}

func isTDSWhereParamName(sqlText, paramName string) bool {
	if sqlText == "" || paramName == "" {
		return false
	}
	toks, ok := tokenizeTDSSQL(sqlText)
	if !ok {
		return false
	}
	isUD, whereIdx := tdsSQLUpdateDeleteWhereIndex(toks)
	if !isUD || whereIdx < 0 {
		return false
	}
	target := "@" + strings.TrimPrefix(paramName, "@")
	for i := whereIdx + 1; i < len(toks); i++ {
		if toks[i].kind == tdsSQLTokWord && strings.EqualFold(toks[i].text, target) {
			return true
		}
	}
	return false
}

func piiBareKindCanMaskField(kind, target string) bool {
	if kind == "" || target == "" {
		return true
	}
	if kind == target || strings.Contains(target, kind) || strings.Contains(kind, target) {
		return true
	}
	switch kind {
	case "email", "e-mail", "phone", "mobile", "tel", "ssn", "credit_card", "card", "iban",
		"ip", "ipv4", "ipv6", "address", "street", "city", "zip", "postal", "dob", "birth",
		"name", "first_name", "last_name", "full_name", "person":
		return false
	}
	return true
}

func (s *dynamicMatchSession) isPIIMaskedField(fieldName string) bool {
	if s == nil || !s.isPIIMaskedMock || strings.TrimSpace(s.piiMaskedFields) == "" {
		return false
	}
	target := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fieldName), "@"))
	for _, raw := range strings.Split(s.piiMaskedFields, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.EqualFold(entry, "and more") || strings.Contains(entry, "...") || strings.Contains(entry, "\u2026") {
			return true
		}
		kind, path := "", entry
		if k, p, ok := strings.Cut(entry, ":"); ok {
			kind = strings.ToLower(strings.TrimSpace(k))
			path = strings.TrimSpace(p)
		}
		lowPath := strings.ToLower(path)
		if lowPath == "" || lowPath == "a field" || lowPath == "generic" || lowPath == "tds" || lowPath == "unknown" {
			if piiBareKindCanMaskField(kind, target) {
				return true
			}
			continue
		}
		leaf := lowPath
		if dot := strings.LastIndexByte(leaf, '.'); dot >= 0 {
			leaf = leaf[dot+1:]
		}
		leaf = strings.TrimPrefix(leaf, "@")
		if target != "" && (leaf == target || kind == target) {
			return true
		}
	}
	return false
}

func tdsExecSpExecuteSQLWhereIdxs(toks []tdsSQLTok, tokCols map[int]string) map[int]bool {
	if len(toks) < 3 || toks[0].kind != tdsSQLTokWord {
		return nil
	}
	if !strings.EqualFold(toks[0].text, "EXEC") && !strings.EqualFold(toks[0].text, "EXECUTE") {
		return nil
	}
	procEnd := 1
	if procEnd < len(toks) && toks[procEnd].kind == tdsSQLTokWord && strings.EqualFold(toks[procEnd].text, "dbo") &&
		procEnd+2 < len(toks) && toks[procEnd+1].text == "." {
		procEnd += 2
	}
	if procEnd >= len(toks) || toks[procEnd].kind != tdsSQLTokWord || !strings.EqualFold(toks[procEnd].text, "sp_executesql") {
		return nil
	}
	sqlIdx := -1
	for i := procEnd + 1; i < len(toks); i++ {
		if toks[i].kind == tdsSQLTokString {
			sqlIdx = i
			break
		}
	}
	if sqlIdx < 0 {
		return nil
	}
	innerSQL := unquoteTDSSQLString(toks[sqlIdx].text)
	innerToks, ok := tokenizeTDSSQL(innerSQL)
	if !ok {
		return nil
	}
	isUD, innerWhereIdx := tdsSQLUpdateDeleteWhereIndex(innerToks)
	if !isUD || innerWhereIdx < 0 {
		return nil
	}
	whereParams := make(map[string]bool)
	for i := innerWhereIdx + 1; i < len(innerToks); i++ {
		if innerToks[i].kind == tdsSQLTokWord && strings.HasPrefix(innerToks[i].text, "@") {
			whereParams[strings.ToLower(strings.TrimPrefix(innerToks[i].text, "@"))] = true
		}
	}
	if len(whereParams) == 0 {
		return nil
	}
	var declOrder []string
	declIdx := -1
	for i := sqlIdx + 1; i < len(toks); i++ {
		if toks[i].kind == tdsSQLTokString {
			declIdx = i
			declToks, okD := tokenizeTDSSQL(unquoteTDSSQLString(toks[i].text))
			if okD {
				for _, dt := range declToks {
					if dt.kind == tdsSQLTokWord && strings.HasPrefix(dt.text, "@") {
						declOrder = append(declOrder, strings.ToLower(strings.TrimPrefix(dt.text, "@")))
					}
				}
			}
			break
		}
	}
	if declIdx < 0 {
		return nil
	}
	out := make(map[int]bool)
	posArg := 0
	for i := declIdx + 1; i < len(toks); i++ {
		if toks[i].kind != tdsSQLTokString {
			continue
		}
		col := strings.ToLower(strings.TrimPrefix(tokCols[i], "@"))
		if col != "" {
			if whereParams[col] {
				out[i] = true
			}
		} else if posArg < len(declOrder) && whereParams[declOrder[posArg]] {
			out[i] = true
		}
		posArg++
	}
	return out
}

func unquoteTDSSQLString(lit string) string {
	s := lit
	if len(s) >= 3 && (s[0] == 'N' || s[0] == 'n') && s[1] == '\'' && s[len(s)-1] == '\'' {
		s = s[2 : len(s)-1]
	} else if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
	}
	return strings.ReplaceAll(s, "''", "'")
}

func matchTDSHookedValue(sess *dynamicMatchSession, fieldName, recVal, liveVal, hookLiveVal string, refuseOnMismatch bool) (bool, genericMatchVerdict) {
	if recVal == liveVal {
		return false, genericMatchVerdict{}
	}
	if hookLiveVal != "" && hookLiveVal != liveVal {
		if hookLiveVal == recVal {
			if sess != nil {
				sess.hookValueMatched = true
			}
			sess.noteEqualLeaf(fieldName, recVal)
			return true, sameVerdict()
		}
		rt := bytes.TrimSpace([]byte(recVal))
		ht := bytes.TrimSpace([]byte(hookLiveVal))
		lt := bytes.TrimSpace([]byte(liveVal))
		if looksLikeJSONContainer(rt) && looksLikeJSONContainer(ht) && looksLikeJSONContainer(lt) &&
			json.Valid(rt) && json.Valid(ht) && json.Valid(lt) {
			return matchTDSHookedJSONValue(sess, fieldName, rt, lt, ht, refuseOnMismatch)
		}
		if sess == nil || !sess.isPIIMaskedField(fieldName) {
			if sess != nil {
				sess.hookValueMismatched = true
			}
			if refuseOnMismatch && sess.isHookValueRecorded(hookLiveVal, liveVal) {
				return true, refuseGeneric(reasonDynamicVal, fieldName)
			}
		}
		return false, genericMatchVerdict{}
	}
	if hasPayloadHook() && sess != nil && sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(recVal) {
		return true, sess.markUnclear(fieldName, "masked_inline_value")
	}
	return false, genericMatchVerdict{}
}

func matchTDSHookedJSONValue(sess *dynamicMatchSession, fieldName string, recBytes, liveBytes, hookBytes []byte, refuseOnMismatch bool) (bool, genericMatchVerdict) {
	decode := func(b []byte) (any, bool) {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		return v, true
	}
	rv, okR := decode(recBytes)
	lv, okL := decode(liveBytes)
	hv, okH := decode(hookBytes)
	if !okR || !okL || !okH {
		return false, genericMatchVerdict{}
	}
	const maxNodes = 256
	const maxDepth = 16
	nodes := 0
	var refusedField string
	var walk func(path string, r, l, h any, depth int) bool
	walk = func(path string, r, l, h any, depth int) bool {
		if depth > maxDepth || nodes >= maxNodes {
			return true
		}
		nodes++
		switch lm := l.(type) {
		case map[string]any:
			hm, okH := h.(map[string]any)
			rm, okR := r.(map[string]any)
			if !okH || !okR {
				return true
			}
			for k, lVal := range lm {
				child := k
				if path != "" {
					child = path + "." + k
				}
				if !walk(child, rm[k], lVal, hm[k], depth+1) {
					return false
				}
			}
		case []any:
			ha, okH := h.([]any)
			ra, okR := r.([]any)
			if !okH || !okR || len(lm) != len(ha) || len(lm) != len(ra) {
				return true
			}
			for i := range lm {
				if !walk(path+"[]", ra[i], lm[i], ha[i], depth+1) {
					return false
				}
			}
		case string:
			hs, okH := h.(string)
			rs, okR := r.(string)
			if !okH || !okR || hs == lm {
				return true
			}
			if hs == rs {
				if sess != nil {
					sess.hookValueMatched = true
				}
				sess.noteEqualLeaf(path, rs)
				return true
			}
			if sess == nil || !sess.isPIIMaskedField(path) {
				if sess != nil {
					sess.hookValueMismatched = true
				}
				if refuseOnMismatch && sess.isHookValueRecorded(hs, lm) {
					refusedField = path
					return false
				}
			}
		}
		return true
	}
	if !walk(fieldName, rv, lv, hv, 0) {
		return true, refuseGeneric(reasonDynamicVal, refusedField)
	}
	return true, matchJSONBytes(sess, recBytes, hookBytes)
}

// tdsHookedFieldsMatchRecorded verifies that every scalar/JSON leaf modified by
// the replay payload hook (hookVal != liveVal) on a TDS SQL Batch (0x01) or RPC
// (0x03) matches the recorded masked value in recRaw. Used on read candidates
// so a foreign masked email/token on the same clear ID is refused.
func tdsHookedFieldsMatchRecorded(recRaw, liveRaw, hookRaw []byte) bool {
	if len(recRaw) < 8 || len(liveRaw) < 8 || len(hookRaw) < 8 {
		return true
	}
	if recRaw[0] != liveRaw[0] || hookRaw[0] != liveRaw[0] {
		return true
	}
	if liveRaw[0] != 0x01 && liveRaw[0] != 0x03 {
		return true
	}
	rInfo := buildPreparedTDSInfo(recRaw)
	lInfo := buildPreparedTDSInfo(liveRaw)
	hInfo := buildPreparedTDSInfo(hookRaw)
	if rInfo == nil || lInfo == nil || hInfo == nil || !rInfo.ok || !lInfo.ok || !hInfo.ok {
		return true
	}
	checkVal := func(recVal, liveVal, hookVal string) bool {
		if hookVal == "" || hookVal == liveVal || hookVal == recVal {
			return true
		}
		rt := bytes.TrimSpace([]byte(recVal))
		lt := bytes.TrimSpace([]byte(liveVal))
		ht := bytes.TrimSpace([]byte(hookVal))
		if !looksLikeJSONContainer(rt) || !looksLikeJSONContainer(lt) || !looksLikeJSONContainer(ht) ||
			!json.Valid(rt) || !json.Valid(lt) || !json.Valid(ht) {
			return false
		}
		decode := func(b []byte) (any, bool) {
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			var v any
			if err := dec.Decode(&v); err != nil {
				return nil, false
			}
			return v, true
		}
		rv, okR := decode(rt)
		lv, okL := decode(lt)
		hv, okH := decode(ht)
		if !okR || !okL || !okH {
			return false
		}
		nodes := 0
		var walk func(r, l, h any, depth int) bool
		walk = func(r, l, h any, depth int) bool {
			if depth > 16 || nodes >= 256 {
				return true
			}
			nodes++
			switch lm := l.(type) {
			case map[string]any:
				hm, okH := h.(map[string]any)
				rm, okR := r.(map[string]any)
				if !okH || !okR {
					return false
				}
				for k, lVal := range lm {
					if !walk(rm[k], lVal, hm[k], depth+1) {
						return false
					}
				}
			case []any:
				ha, okH := h.([]any)
				ra, okR := r.([]any)
				if !okH || !okR || len(lm) != len(ha) || len(lm) != len(ra) {
					return false
				}
				for i := range lm {
					if !walk(ra[i], lm[i], ha[i], depth+1) {
						return false
					}
				}
			case string:
				hs, okH := h.(string)
				rs, okR := r.(string)
				if !okH || !okR {
					return false
				}
				if hs != lm && hs != rs {
					return false
				}
			}
			return true
		}
		return walk(rv, lv, hv, 0)
	}
	if liveRaw[0] == 0x03 && rInfo.rpcOK && lInfo.rpcOK && hInfo.rpcOK {
		if len(rInfo.rpc.params) != len(lInfo.rpc.params) || len(hInfo.rpc.params) != len(lInfo.rpc.params) {
			return true
		}
		for i := range lInfo.rpc.params {
			if !checkVal(rInfo.rpc.params[i].val, lInfo.rpc.params[i].val, hInfo.rpc.params[i].val) {
				return false
			}
		}
		return true
	}
	if liveRaw[0] == 0x01 && rInfo.batchToksOK && lInfo.batchToksOK && hInfo.batchToksOK {
		if len(rInfo.batchToks) != len(lInfo.batchToks) || len(hInfo.batchToks) != len(lInfo.batchToks) {
			return true
		}
		for i := range lInfo.batchToks {
			if !checkVal(
				rInfo.batchToks[i].text,
				lInfo.batchToks[i].text,
				hInfo.batchToks[i].text,
			) {
				return false
			}
		}
	}
	return true
}

func matchTDSBoundParamValue(sess *dynamicMatchSession, fieldName, recVal, liveVal string) genericMatchVerdict {
	rt := bytes.TrimSpace([]byte(recVal))
	lt := bytes.TrimSpace([]byte(liveVal))
	if looksLikeJSONContainer(rt) && looksLikeJSONContainer(lt) && json.Valid(rt) && json.Valid(lt) {
		return matchJSONBytes(sess, rt, lt)
	}
	if sess != nil && sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(recVal) {
		sess.maskedInlineCount++
		return sess.markUnclear(fieldName, "masked_inline_value")
	}
	return matchTokenOrSegmented(sess, fieldName, recVal, liveVal)
}

func isPlausibleTDSSQLText(s string) bool {
	if len(s) == 0 {
		return false
	}
	asciiPrintable := 0
	asciiLetter := 0
	total := 0
	for _, r := range s {
		total++
		if r == '\t' || r == '\r' || r == '\n' || (r >= 0x20 && r <= 0x7e) {
			asciiPrintable++
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				asciiLetter++
			}
		}
	}
	return asciiLetter > 0 && asciiPrintable*2 >= total
}

func matchTDSPacketsWithPrep(sess *dynamicMatchSession, recPrep, livePrep *preparedGenericPayload) (bool, genericMatchVerdict) {
	if recPrep != nil && livePrep != nil && len(recPrep.raw) >= 8 && len(livePrep.raw) >= 8 &&
		recPrep.raw[0] == 0x10 && livePrep.raw[0] == 0x10 {
		recNorm, okR := normalizeTDSLogin7ForColdCache(recPrep.raw)
		if okR {
			if liveNorm, okLN := normalizeTDSLogin7ForColdCache(livePrep.raw); okLN && bytes.Equal(recNorm, liveNorm) {
				sess.noteEqualLeaf("tds_login7", "norm_exact")
				return true, sameVerdict()
			}
			if hookRaw, _, okHook := livePrep.getHookedTDS(); okHook {
				if hookNorm, okL := normalizeTDSLogin7ForColdCache(hookRaw); okL {
					if bytes.Equal(recNorm, hookNorm) {
						sess.noteEqualLeaf("tds_login7", "hook_exact")
						return true, sameVerdict()
					}
				}
			}
			if sess != nil && sess.noiseChecker != nil && tdsLogin7PasswordNoisyWithNC(recPrep.raw, sess.noiseChecker) {
				if recNoPw, okRN := normalizeTDSLogin7ForColdCacheOpts(recPrep.raw, false); okRN {
					if liveNoPw, okLN := normalizeTDSLogin7ForColdCacheOpts(livePrep.raw, false); okLN && bytes.Equal(recNoPw, liveNoPw) {
						sess.noteEqualLeaf("tds_login7", "masked_pw_no_pw_exact")
						return true, appMadeVerdict()
					}
				}
			}
		}
	}
	if !recPrep.isTDSPacket() || !livePrep.isTDSPacket() {
		return false, genericMatchVerdict{}
	}
	hookRaw, hookInfo, okHook := livePrep.getHookedTDS()
	if okHook && bytes.Equal(recPrep.raw, hookRaw) {
		if sess != nil {
			sess.hookValueMatched = true
		}
		sess.noteEqualLeaf("tds_hook_exact", "1")
		return true, sameVerdict()
	}
	return matchTDSPacketsWithInfo(sess, recPrep.getTDS(), livePrep.getTDS(), hookInfo)
}

func matchTDSPacketsWithInfo(sess *dynamicMatchSession, recInfo, liveInfo, hookLiveInfo *preparedTDSInfo) (bool, genericMatchVerdict) {
	if recInfo == nil || liveInfo == nil || !recInfo.ok || !liveInfo.ok {
		// Preserve existing binary fallback for truncated or unparseable frames.
		return false, genericMatchVerdict{}
	}
	if recInfo.pktType != liveInfo.pktType {
		return true, refuseGeneric(reasonCommand, "tds_packet_type")
	}
	if recInfo.pktType == 0x01 {
		if !recInfo.batchSQLOK || !liveInfo.batchSQLOK {
			return false, genericMatchVerdict{}
		}
		if liveInfo.batchInnerOK {
			if liveInfo.batchInnerWrite || !liveInfo.batchInnerSel {
				sess.strictWriteCommand = true
			} else {
				sess.tdsReadCommand = true
			}
		} else if liveInfo.batchHasWrite {
			sess.strictWriteCommand = true
		} else if liveInfo.batchIsExec {
			sess.strictWriteCommand = true
		} else if liveInfo.batchHasSel {
			sess.tdsReadCommand = true
		}
		hookSQL := ""
		if hookLiveInfo != nil && hookLiveInfo.batchSQLOK {
			hookSQL = hookLiveInfo.batchSQL
		}
		return true, matchTDSSQLStatementWithHook(sess, recInfo.batchSQL, liveInfo.batchSQL, hookSQL)
	}
	// RPC Request (0x03).
	if !recInfo.rpcOK || !liveInfo.rpcOK {
		return false, genericMatchVerdict{}
	}
	recRPC := recInfo.rpc
	liveRPC := liveInfo.rpc
	if recRPC.procID != liveRPC.procID ||
		(recRPC.procID == 0 && !strings.EqualFold(recRPC.procName, liveRPC.procName)) {
		return true, refuseGeneric(reasonCommand, "tds_rpc_proc")
	}
	if len(recRPC.params) != len(liveRPC.params) {
		return true, refuseGeneric(reasonItemCount, "tds_rpc_param_count")
	}
	stmtIdx, declIdx := recInfo.stmtIdx, recInfo.declIdx
	var paramCols map[string]string
	declParamNames := liveInfo.declParamNames
	var execParamCols []string
	boundStartIdx := recInfo.boundStartIdx
	if recRPC.procID == 12 {
		tdsEcho := sess.tdsEcho
		if tdsEcho == nil {
			tdsEcho = sess.echo
		}
		if tdsEcho != nil && len(recRPC.params) >= 1 && !recRPC.params[0].isNull && !liveRPC.params[0].isNull {
			recH, errR := strconv.ParseInt(recRPC.params[0].val, 10, 32)
			liveH, errL := strconv.ParseInt(liveRPC.params[0].val, 10, 32)
			if errR == nil {
				recCols, recKnown, recAmb := tdsEcho.lookupTDSPreparedCols(sess.tdsRecConnID, int32(recH))
				if errL == nil && liveH != recH {
					liveCols, liveKnown, liveAmb := tdsEcho.lookupTDSPreparedCols(sess.tdsRecConnID, int32(liveH))
					if recKnown && !recAmb && liveKnown && !liveAmb && !tdsStringSlicesEqual(recCols, liveCols) &&
						!tdsEcho.tdsAnyConnHasHandleCols(int32(liveH), recCols) {
						return true, refuseGeneric(reasonCommand, "tds_rpc_handle")
					}
				}
				if recKnown && !recAmb {
					execParamCols = recCols
				}
				if errL == nil {
					if isSel, knownSel := tdsEcho.lookupTDSPreparedSelect(sess.tdsRecConnID, int32(liveH)); knownSel && isSel {
						sess.tdsReadCommand = true
					}
				}
			}
		}
	}
	var inParamGroups [][]string
	if stmtIdx >= 0 && stmtIdx < len(liveRPC.params) && !liveRPC.params[stmtIdx].isNull {
		paramCols = liveInfo.paramCols
		inParamGroups = liveInfo.inParamGroups
		if recRPC.procID != 11 {
			if liveInfo.stmtHasWrite {
				sess.strictWriteCommand = true
			} else if liveInfo.stmtHasSel {
				sess.tdsReadCommand = true
			}
		}
	} else if recRPC.procID == 12 || recRPC.procID == 0 {
		// sp_execute (12) and named stored procedures (0) carry no inline SQL
		// text, so bound customer/payer string changes stay strictly judged.
		sess.strictWriteCommand = true
	}
	var inListEqualIdx map[int]bool
	if sess.tdsReadCommand && len(inParamGroups) > 0 {
		inListEqualIdx = collectTDSRPCInUUIDEqualIdxs(recRPC, liveRPC, stmtIdx, declIdx, boundStartIdx, declParamNames, inParamGroups)
	}
	// Check the SQL statement and parameter declarations BEFORE judging any
	// bound time, number, or UUID parameter.
	if stmtIdx >= 0 && stmtIdx < len(recRPC.params) {
		if sess.canceled() {
			return true, genericMatchVerdict{}
		}
		rp, lp := recRPC.params[stmtIdx], liveRPC.params[stmtIdx]
		if rp.isNull != lp.isNull {
			return true, refuseGeneric(reasonDynamicVal, "tds_sql")
		}
		if !rp.isNull {
			hookStmtSQL := ""
			if hookLiveInfo != nil && hookLiveInfo.rpcOK && stmtIdx < len(hookLiveInfo.rpc.params) && !hookLiveInfo.rpc.params[stmtIdx].isNull {
				hookStmtSQL = hookLiveInfo.rpc.params[stmtIdx].val
			}
			if v := matchTDSSQLStatementWithHook(sess, rp.val, lp.val, hookStmtSQL); v.isRefused() {
				return true, v
			}
		}
	}
	if declIdx >= 0 && declIdx < len(recRPC.params) {
		if sess.canceled() {
			return true, genericMatchVerdict{}
		}
		rp, lp := recRPC.params[declIdx], liveRPC.params[declIdx]
		if rp.isNull != lp.isNull {
			return true, refuseGeneric(reasonKeyMismatch, "tds_param_decl")
		}
		if !rp.isNull {
			if recInfo.declNorm != liveInfo.declNorm {
				return true, refuseGeneric(reasonKeyMismatch, "tds_param_decl")
			}
			sess.noteEqualLeaf("tds_param_decl", lp.val)
		}
	}
	for i := range recRPC.params {
		if sess.canceled() {
			return true, genericMatchVerdict{}
		}
		if i == stmtIdx || i == declIdx {
			continue
		}
		rp, lp := recRPC.params[i], liveRPC.params[i]
		if (recRPC.procID == 12 || recRPC.procID == 15) && i == 0 {
			if rp.isNull != lp.isNull {
				return true, refuseGeneric(reasonCommand, "tds_rpc_handle")
			}
			if rp.val == lp.val {
				sess.noteEqualLeaf("tds_handle", lp.val)
			} else {
				// Pooled connections may assign a different prepared handle to
				// the same statement; mark Unclear so equal handles rank first.
				sess.markUnclear("tds_handle", "tds_rpc_handle_unclear")
			}
			continue
		}
		if (recRPC.procID == 11 || recRPC.procID == 13) && i == 0 {
			if rp.isNull == lp.isNull && rp.val == lp.val {
				sess.noteEqualLeaf("tds_handle", lp.val)
			} else {
				sess.markUnclear("tds_handle", "tds_handle_out")
			}
			continue
		}
		if recRPC.procID == 0 && recRPC.procName != "" && (rp.name != "" || lp.name != "") {
			if !strings.EqualFold(rp.name, lp.name) {
				return true, refuseGeneric(reasonKeyMismatch, "tds_rpc_param_name")
			}
		}
		fieldName := strings.TrimPrefix(lp.name, "@")
		if fieldName == "" {
			fieldName = strings.TrimPrefix(rp.name, "@")
		}
		if fieldName == "" && boundStartIdx > 0 && i >= boundStartIdx {
			if bi := i - boundStartIdx; bi < len(declParamNames) {
				fieldName = declParamNames[bi]
			}
		}
		if fieldName == "" {
			fieldName = fmt.Sprintf("tds_param_%d", i)
		}
		judgeField := fieldName
		hasRealCol := false
		if mapped := paramCols[strings.ToLower(fieldName)]; mapped != "" {
			judgeField = mapped
			hasRealCol = true
		} else if recRPC.procID == 12 && i >= 1 {
			if bi := i - 1; bi < len(execParamCols) && execParamCols[bi] != "" {
				judgeField = execParamCols[bi]
				hasRealCol = true
			}
		} else if !isTDSPositionalParamName(fieldName) && !strings.HasPrefix(fieldName, "tds_param_") {
			hasRealCol = true
		}
		if rp.isNull != lp.isNull {
			return true, refuseGeneric(reasonDynamicVal, judgeField)
		}
		if rp.isNull && lp.isNull {
			continue
		}
		if rp.val == lp.val || inListEqualIdx[i] {
			if sess.outsideRecording && rp.val == lp.val && isTDSWeekdayFieldName(judgeField) && (!sess.opts.Now.IsZero() || sess.hasCallDate) {
				recDate, liveDate, hasDate := sess.recCallDate, sess.liveCallDate, sess.hasCallDate
				if !hasDate {
					for j := range recRPC.params {
						if j == stmtIdx || j == declIdx || recRPC.params[j].isNull || liveRPC.params[j].isNull {
							continue
						}
						if pdR := integrations.ParseShapeBucketDate(recRPC.params[j].val, 0); pdR.Kind == 1 || pdR.Kind == 2 {
							if pdL := integrations.ParseShapeBucketDate(liveRPC.params[j].val, 0); pdL.Kind == 1 || pdL.Kind == 2 {
								recDate = time.Unix(int64(pdR.DayEpoch)*86400, 0).UTC()
								liveDate = time.Unix(int64(pdL.DayEpoch)*86400, 0).UTC()
								hasDate = true
								break
							}
						}
					}
				}
				recFitted := (hasDate && tdsWeekdayPairFitsDates("", time.Time{}, rp.val, recDate, time.UTC)) ||
					(!sess.opts.RecordedAt.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, rp.val, sess.opts.RecordedAt, sess.opts.AppZone))
				liveFitted := (hasDate && tdsWeekdayPairFitsDates("", time.Time{}, lp.val, liveDate, time.UTC)) ||
					(!sess.opts.Now.IsZero() && tdsWeekdayPairFitsDates("", time.Time{}, lp.val, sess.opts.Now, sess.opts.AppZone))
				if recFitted && !liveFitted {
					return true, refuseGeneric(reasonDynamicVal, judgeField)
				}
			}
			sess.noteEqualLeaf(judgeField, lp.val)
			continue
		}
		if sess.tdsReadCommand && (rp.isGUID || lp.isGUID) {
			switch sess.checkExistingBinding(rp.val, lp.val) {
			case bindingMatched:
				continue
			case bindingConflict:
				if sess.isTDSInboundPairMatch(rp.val, lp.val, true) {
					sess.usedDyn = true
					sess.dynCount++
					sess.bindLocal(rp.val, lp.val, true)
					sess.noteNonDateAppMade(lp.val)
					continue
				}
				if sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(rp.val) {
					sess.maskedInlineCount++
					sess.markUnclear(judgeField, "masked_inline_value")
					continue
				}
				return true, refuseGeneric(reasonTDSReadUnboundID, judgeField)
			}
			if sess.allowTDSReadUnboundUUIDForField(judgeField, rp.val, lp.val, true) {
				sess.usedDyn = true
				sess.dynCount++
				sess.bindLocal(rp.val, lp.val, true)
				sess.noteNonDateAppMade(lp.val)
				continue
			}
			if sess.noiseChecker != nil && sess.noiseChecker.IsNoisy(rp.val) {
				sess.maskedInlineCount++
				sess.markUnclear(judgeField, "masked_inline_value")
				continue
			}
			return true, refuseGeneric(reasonTDSReadUnboundID, judgeField)
		}
		hasSQLText := stmtIdx >= 0 && stmtIdx < len(liveRPC.params) && !liveRPC.params[stmtIdx].isNull
		inWhereParam := hasSQLText && liveInfo.stmtHasWrite && isTDSWhereParamName(liveRPC.params[stmtIdx].val, fieldName)
		refuseHookMismatch := !sess.strictWriteCommand || inWhereParam
		hookParamVal := ""
		if hookLiveInfo != nil && hookLiveInfo.rpcOK && i < len(hookLiveInfo.rpc.params) && !hookLiveInfo.rpc.params[i].isNull {
			hookParamVal = hookLiveInfo.rpc.params[i].val
		}
		if handled, rv := matchTDSHookedValue(sess, judgeField, rp.val, lp.val, hookParamVal, refuseHookMismatch); handled {
			if rv.isRefused() {
				if inWhereParam {
					rv.refusedTDSWhereKey = true
				}
				return true, rv
			}
			continue
		}
		if fieldName != "" && fieldName != judgeField && sess.isLearnedMarkedField(fieldName, rp.val) {
			sess.noteOpenOwnUnclearDiff(judgeField, rp.val, lp.val)
			sess.markUnclear(judgeField, "learned_mark_field")
			continue
		}
		v := matchTDSParamOrNumber(sess, judgeField, rp.val, lp.val, hasRealCol, hasSQLText)
		if v.isRefused() {
			if inWhereParam {
				v.refusedTDSWhereKey = true
			}
			return true, v
		}
		if inWhereParam && isTDSWriteWhereKeyUnclearRefusal(sess, judgeField, rp.val, lp.val, v) {
			rv := refuseGeneric(reasonDynamicVal, judgeField)
			rv.refusedTDSWhereKey = true
			return true, rv
		}
		if !sess.tdsReadCommand && rp.isGUID && lp.isGUID && rp.val != lp.val {
			if sess.checkExistingBinding(rp.val, lp.val) == bindingNone {
				sess.bindLocal(rp.val, lp.val, true)
			}
		}
	}
	if sess.anyUnclear {
		return true, unclearVerdict(sess.unclearField)
	}
	return true, appMadeVerdict()
}

func noteTDSExactEqualLeaves(sess *dynamicMatchSession, raw []byte) bool {
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok {
		return false
	}
	if pktType == 0x01 {
		sql, okS := decodeUTF16LEString(skipTDSAllHeaders(payload))
		if !okS || !isPlausibleTDSSQLText(sql) {
			return false
		}
		sess.noteEqualLeaf("tds_sql", sql)
		return true
	}
	rpc, okRPC := parseTDSRPCRequest(payload)
	if !okRPC {
		return false
	}
	for i, p := range rpc.params {
		if p.isNull {
			continue
		}
		fieldName := strings.TrimPrefix(p.name, "@")
		if fieldName == "" {
			fieldName = fmt.Sprintf("tds_param_%d", i)
		}
		sess.noteEqualLeaf(fieldName, p.val)
	}
	return true
}

func isTDSReadUUIDPair(kind dynamicval.Kind, recVal, liveVal string) bool {
	return kind == dynamicval.KindUUID ||
		(isCanonicalUUID36(recVal) && isCanonicalUUID36(liveVal)) ||
		(dynamicval.IsUUID(recVal) && dynamicval.IsUUID(liveVal)) ||
		(dynamicval.IsUUIDNoDash(recVal) && dynamicval.IsUUIDNoDash(liveVal))
}

func normalizeTDSUUIDKey(val string, isGUID bool) (string, bool) {
	v := strings.TrimSpace(val)
	if v == "" {
		return "", false
	}
	if isGUID && len(v) == 32 {
		if b, err := hex.DecodeString(v); err == nil && len(b) == 16 {
			return formatTDSGUID(b), true
		}
	}
	if isCanonicalUUID36(v) || dynamicval.IsUUID(v) {
		return strings.ToLower(v), true
	}
	if dynamicval.IsUUIDNoDash(v) && len(v) == 32 {
		low := strings.ToLower(v)
		return low[0:8] + "-" + low[8:12] + "-" + low[12:16] + "-" + low[16:20] + "-" + low[20:32], true
	}
	return "", false
}

// extractTDSSQLInParamGroups finds every `IN (@p0, @p1,...)` parameter list
// with at least 2 distinct parameters where each parameter appears solely
// inside that IN list in the SQL statement.
func extractTDSSQLInParamGroups(toks []tdsSQLTok) [][]string {
	n := len(toks)
	if n < 6 {
		return nil
	}
	paramCount := make(map[string]int, 8)
	for _, tk := range toks {
		if tk.kind == tdsSQLTokWord && strings.HasPrefix(tk.text, "@") && len(tk.text) > 1 {
			paramCount[strings.ToLower(tk.text[1:])]++
		}
	}
	var groups [][]string
	for i := 0; i+5 < n; i++ {
		if toks[i].kind != tdsSQLTokWord || !strings.EqualFold(toks[i].text, "IN") {
			continue
		}
		if toks[i+1].kind != tdsSQLTokPunct || toks[i+1].text != "(" {
			continue
		}
		var names []string
		seen := make(map[string]struct{}, 4)
		k := i + 2
		valid := true
		for k < n {
			tk := toks[k]
			if tk.kind != tdsSQLTokWord || !strings.HasPrefix(tk.text, "@") || len(tk.text) <= 1 {
				valid = false
				break
			}
			pn := strings.ToLower(tk.text[1:])
			if paramCount[pn] != 1 {
				valid = false
				break
			}
			if _, dup := seen[pn]; dup {
				valid = false
				break
			}
			seen[pn] = struct{}{}
			names = append(names, pn)
			k++
			if k >= n || toks[k].kind != tdsSQLTokPunct {
				valid = false
				break
			}
			if toks[k].text == "," {
				k++
				continue
			}
			if toks[k].text == ")" {
				break
			}
			valid = false
			break
		}
		if valid && k < n && toks[k].kind == tdsSQLTokPunct && toks[k].text == ")" && len(names) >= 2 {
			groups = append(groups, names)
			i = k
		}
	}
	return groups
}

// collectTDSRPCInUUIDEqualIdxs compares UUID parameters of each SQL IN list as
// a multiset; when both sides carry the exact same set of UUIDs in any order,
// every RPC parameter index in that IN list is returned as equal.
func collectTDSRPCInUUIDEqualIdxs(
	recRPC, liveRPC tdsRPCRequest,
	stmtIdx, declIdx, boundStartIdx int,
	declParamNames []string,
	inGroups [][]string,
) map[int]bool {
	if len(inGroups) == 0 {
		return nil
	}
	idxByName := make(map[string]int, len(recRPC.params))
	for i := range recRPC.params {
		if i == stmtIdx || i == declIdx {
			continue
		}
		if (recRPC.procID == 11 || recRPC.procID == 12 || recRPC.procID == 13 || recRPC.procID == 15) && i == 0 {
			continue
		}
		name := strings.TrimPrefix(liveRPC.params[i].name, "@")
		if name == "" {
			name = strings.TrimPrefix(recRPC.params[i].name, "@")
		}
		if name == "" && boundStartIdx > 0 && i >= boundStartIdx {
			if bi := i - boundStartIdx; bi < len(declParamNames) {
				name = declParamNames[bi]
			}
		}
		if name != "" {
			idxByName[strings.ToLower(name)] = i
		}
	}
	var equal map[int]bool
	for _, group := range inGroups {
		idxs := make([]int, 0, len(group))
		counts := make(map[string]int, len(group))
		ok := true
		for _, pn := range group {
			idx, exists := idxByName[pn]
			if !exists {
				ok = false
				break
			}
			rp, lp := recRPC.params[idx], liveRPC.params[idx]
			if rp.isNull || lp.isNull {
				ok = false
				break
			}
			rNorm, okR := normalizeTDSUUIDKey(rp.val, rp.isGUID)
			lNorm, okL := normalizeTDSUUIDKey(lp.val, lp.isGUID)
			if !okR || !okL {
				ok = false
				break
			}
			counts[rNorm]++
			counts[lNorm]--
			idxs = append(idxs, idx)
		}
		if !ok {
			continue
		}
		allZero := true
		for _, c := range counts {
			if c != 0 {
				allZero = false
				break
			}
		}
		if !allZero {
			continue
		}
		if equal == nil {
			equal = make(map[int]bool, len(idxs))
		}
		for _, idx := range idxs {
			equal[idx] = true
		}
	}
	return equal
}

// collectTDSSQLInLiteralEqualIdxs compares inline SQL string UUID literals
// inside each `IN ('uuid1', 'uuid2',...)` list as a multiset; when both sides
// hold the exact same UUIDs in any order, those token indices are marked equal.
func collectTDSSQLInLiteralEqualIdxs(rToks, lToks []tdsSQLTok) map[int]bool {
	n := len(rToks)
	if n != len(lToks) || n < 6 {
		return nil
	}
	var equal map[int]bool
	for i := 0; i+5 < n; i++ {
		if rToks[i].kind != tdsSQLTokWord || lToks[i].kind != tdsSQLTokWord ||
			!strings.EqualFold(rToks[i].text, "IN") || !strings.EqualFold(lToks[i].text, "IN") {
			continue
		}
		if rToks[i+1].kind != tdsSQLTokPunct || rToks[i+1].text != "(" ||
			lToks[i+1].kind != tdsSQLTokPunct || lToks[i+1].text != "(" {
			continue
		}
		var idxs []int
		counts := make(map[string]int, 4)
		k := i + 2
		valid := true
		for k < n {
			if rToks[k].kind != tdsSQLTokString || lToks[k].kind != tdsSQLTokString {
				valid = false
				break
			}
			rNorm, okR := normalizeTDSUUIDKey(rToks[k].text, false)
			lNorm, okL := normalizeTDSUUIDKey(lToks[k].text, false)
			if !okR || !okL {
				valid = false
				break
			}
			counts[rNorm]++
			counts[lNorm]--
			idxs = append(idxs, k)
			k++
			if k >= n || rToks[k].kind != tdsSQLTokPunct || lToks[k].kind != tdsSQLTokPunct || rToks[k].text != lToks[k].text {
				valid = false
				break
			}
			if rToks[k].text == "," {
				k++
				continue
			}
			if rToks[k].text == ")" {
				break
			}
			valid = false
			break
		}
		if !valid || k >= n || rToks[k].text != ")" || len(idxs) < 2 {
			continue
		}
		allZero := true
		for _, c := range counts {
			if c != 0 {
				allZero = false
				break
			}
		}
		if allZero {
			if equal == nil {
				equal = make(map[int]bool, len(idxs))
			}
			for _, idx := range idxs {
				equal[idx] = true
			}
		}
		i = k
	}
	return equal
}

func formatBigEndianUUID(b []byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16],
	)
}

func parseUUID16BigEndian(u string) ([16]byte, bool) {
	var out [16]byte
	var hexBuf [32]byte
	n := 0
	for i := 0; i < len(u); i++ {
		c := u[i]
		if c == '-' {
			continue
		}
		if n >= 32 {
			return out, false
		}
		hexBuf[n] = c
		n++
	}
	if n != 32 {
		return out, false
	}
	if _, err := hex.Decode(out[:], hexBuf[:]); err != nil {
		return out, false
	}
	return out, true
}

func swapUUIDEndian(b [16]byte) [16]byte {
	var out [16]byte
	out[0], out[1], out[2], out[3] = b[3], b[2], b[1], b[0]
	out[4], out[5] = b[5], b[4]
	out[6], out[7] = b[7], b[6]
	copy(out[8:], b[8:])
	return out
}

func encodeASCIIUTF16LE(s string) []byte {
	out := make([]byte, len(s)*2)
	for i := 0; i < len(s); i++ {
		out[i*2] = s[i]
	}
	return out
}

func (s *dynamicMatchSession) isTDSInboundPairMatch(recVal, liveVal string, isGUID bool) bool {
	if s == nil || recVal == "" || liveVal == "" || recVal == liveVal {
		return false
	}
	if s.opts.IsInboundPairMatch(recVal, liveVal) {
		return true
	}
	if isCanonicalUUID36(recVal) && isCanonicalUUID36(liveVal) {
		rLow, lLow := strings.ToLower(recVal), strings.ToLower(liveVal)
		if (rLow != recVal || lLow != liveVal) && s.opts.IsInboundPairMatch(rLow, lLow) {
			return true
		}
		rUp, lUp := strings.ToUpper(recVal), strings.ToUpper(liveVal)
		if (rUp != recVal || lUp != liveVal) && s.opts.IsInboundPairMatch(rUp, lUp) {
			return true
		}
	}
	if isGUID && len(recVal) == 32 && len(liveVal) == 32 {
		rb, errR := hex.DecodeString(recVal)
		lb, errL := hex.DecodeString(liveVal)
		if errR == nil && errL == nil && len(rb) == 16 && len(lb) == 16 {
			rMixed, lMixed := formatTDSGUID(rb), formatTDSGUID(lb)
			if s.opts.IsInboundPairMatch(rMixed, lMixed) ||
				s.opts.IsInboundPairMatch(strings.ToUpper(rMixed), strings.ToUpper(lMixed)) {
				return true
			}
			rBE, lBE := formatBigEndianUUID(rb), formatBigEndianUUID(lb)
			if s.opts.IsInboundPairMatch(rBE, lBE) ||
				s.opts.IsInboundPairMatch(strings.ToUpper(rBE), strings.ToUpper(lBE)) {
				return true
			}
		}
	}
	return false
}

func (s *dynamicMatchSession) allowTDSReadUnboundUUIDForField(fieldName, recVal, liveVal string, isGUID bool) bool {
	if s == nil {
		return false
	}
	if s.isTDSInboundPairMatch(recVal, liveVal, isGUID) {
		return true
	}
	if s.appMadeInfo.hasField(fieldName) {
		return true
	}
	if s.outsideRecording && s.inJSONArray && !s.appMadeInfo.hasField(fieldName) {
		return false
	}
	return s.tdsAllowUnboundReadID != nil && s.tdsAllowUnboundReadID(recVal, liveVal, isGUID)
}

type tdsUUIDNeedles struct {
	rawNeedles   [][]byte
	knownStrings []string
}

func buildTDSUUIDNeedles(recVal string, isGUID bool) *tdsUUIDNeedles {
	if recVal == "" {
		return nil
	}
	n := &tdsUUIDNeedles{}
	seenRaw := make(map[string]struct{}, 12)
	addRaw := func(b []byte) {
		if len(b) == 0 {
			return
		}
		k := string(b)
		if _, ok := seenRaw[k]; ok {
			return
		}
		seenRaw[k] = struct{}{}
		n.rawNeedles = append(n.rawNeedles, b)
	}
	seenStr := make(map[string]struct{}, 6)
	addStr := func(s string) {
		if s == "" {
			return
		}
		if _, ok := seenStr[s]; ok {
			return
		}
		seenStr[s] = struct{}{}
		n.knownStrings = append(n.knownStrings, s)
	}
	addCanonText := func(canon string) {
		low := strings.ToLower(canon)
		up := strings.ToUpper(canon)
		addStr(low)
		addStr(up)
		addRaw([]byte(low))
		addRaw([]byte(up))
		addRaw(encodeASCIIUTF16LE(low))
		addRaw(encodeASCIIUTF16LE(up))
		noDash := strings.ReplaceAll(low, "-", "")
		addStr(noDash)
		addRaw([]byte(noDash))
		addRaw([]byte(strings.ToUpper(noDash)))
	}

	addStr(recVal)
	if isGUID && len(recVal) == 32 {
		if b, err := hex.DecodeString(recVal); err == nil && len(b) == 16 {
			var arr [16]byte
			copy(arr[:], b)
			swapped := swapUUIDEndian(arr)
			addRaw(arr[:])
			addRaw(swapped[:])
			addCanonText(formatTDSGUID(arr[:]))
			addCanonText(formatBigEndianUUID(arr[:]))
			return n
		}
	}
	if be, ok := parseUUID16BigEndian(recVal); ok {
		le := swapUUIDEndian(be)
		addRaw(be[:])
		addRaw(le[:])
		addCanonText(formatBigEndianUUID(be[:]))
		return n
	}
	low := strings.ToLower(recVal)
	up := strings.ToUpper(recVal)
	addRaw([]byte(recVal))
	addRaw([]byte(low))
	addRaw([]byte(up))
	addRaw(encodeASCIIUTF16LE(recVal))
	return n
}

func tdsBytesContainUUID(raw []byte, needles *tdsUUIDNeedles) bool {
	if needles == nil || len(raw) == 0 || len(needles.rawNeedles) == 0 {
		return false
	}
	for _, nd := range needles.rawNeedles {
		if bytes.Contains(raw, nd) {
			return true
		}
	}
	return false
}

type tdsOwnMockSummary struct {
	reqRaw  []byte
	respRaw []byte
}

type tdsReadUnboundKey struct {
	mock    *models.Mock
	recVal  string
	liveVal string
}

func buildTDSOwnMockSummary(m *models.Mock) *tdsOwnMockSummary {
	sum := &tdsOwnMockSummary{}
	if m == nil {
		return sum
	}
	if len(m.Spec.GenericRequests) > 0 {
		if raw, ok := recordedPayloadsBytes(m.Spec.GenericRequests, maxGenericDynamicValBytes); ok {
			sum.reqRaw = raw
		}
	}
	if len(m.Spec.GenericResponses) > 0 {
		if raw, ok := recordedPayloadsBytes(m.Spec.GenericResponses, maxGenericDynamicValBytes); ok {
			sum.respRaw = raw
		}
	}
	return sum
}

// extractTDSPayloadUUIDKeys extracts normalized UUID strings (32-char lowercase
// hex and canonical 36-char lowercase UUIDs in both mixed-endian and big-endian
// forms) from an MS-TDS SQL Batch (0x01) or RPC (0x03) payload.
func extractTDSPayloadUUIDKeys(raw []byte, add func(string)) {
	if len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) {
		return
	}
	pktType, payload, ok := reassembleTDSPacket(raw)
	if !ok {
		return
	}
	addCanonical := func(u string) {
		low := strings.ToLower(u)
		add(low)
		add(strings.ReplaceAll(low, "-", ""))
	}
	scanSQL := func(sql string) {
		for _, m := range tdsCanonicalUUIDInSQLRe.FindAllString(sql, -1) {
			addCanonical(m)
		}
	}
	if pktType == 0x01 {
		if sql, okS := decodeUTF16LEString(skipTDSAllHeaders(payload)); okS {
			scanSQL(sql)
		}
		return
	}
	rpc, okRPC := parseTDSRPCRequestOpts(payload, true)
	if !okRPC {
		return
	}
	for _, p := range rpc.params {
		if p.isNull || p.val == "" {
			continue
		}
		if p.isGUID && len(p.val) == 32 {
			add(strings.ToLower(p.val))
			if b, err := hex.DecodeString(p.val); err == nil && len(b) == 16 {
				addCanonical(formatTDSGUID(b))
				addCanonical(formatBigEndianUUID(b))
			}
			continue
		}
		if isCanonicalUUID36(p.val) {
			addCanonical(p.val)
			continue
		}
		if len(p.val) >= 36 {
			scanSQL(p.val)
		}
	}
}

var tdsCanonicalUUIDInSQLRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

const maxTDSSetUUIDOwners = 524288

func parseTDSUUID16(s string) ([16]byte, bool) {
	var out [16]byte
	var hexBuf [32]byte
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' {
			continue
		}
		if n >= 32 {
			return out, false
		}
		hexBuf[n] = c
		n++
	}
	if n != 32 {
		return out, false
	}
	if _, err := hex.Decode(out[:], hexBuf[:]); err != nil {
		return out, false
	}
	return out, true
}

func tdsSetOwnerNameHash(name string) uint64 {
	if name == "" {
		return 0
	}
	var h uint64 = 14695981039346656037
	for i := 0; i < len(name); i++ {
		h ^= uint64(name[i])
		h *= 1099511628211
	}
	if h == 0 {
		h = 1
	}
	return h
}

func tdsSetUUIDBelongsToOtherMock(db integrations.MockMemDb, echo *genericDynamicEchoState, echoEpoch uint64, candName string, needles *tdsUUIDNeedles) bool {
	if db == nil || echo == nil || needles == nil || len(needles.knownStrings) == 0 {
		return false
	}
	recGen, hasGen := integrations.RecordedSetGenOf(db)
	var owners map[[16]byte]uint64
	var truncated bool
	for {
		echo.mu.Lock()
		if echo.tdsSetUUIDScanned && (!hasGen || (echo.tdsSetUUIDHasGen && echo.tdsSetUUIDGen == recGen)) {
			owners = echo.tdsSetUUIDOwners
			truncated = echo.tdsSetUUIDTruncated
			echo.mu.Unlock()
			break
		}
		if wait := echo.tdsSetUUIDWait; wait != nil {
			echo.mu.Unlock()
			<-wait
			continue
		}
		wait := make(chan struct{})
		echo.tdsSetUUIDWait = wait
		echo.mu.Unlock()

		// Single-flight disk walk with ZERO echo locks held so test-boundary
		// callbacks (swapMu -> echo.mu) never deadlock against Range* (swapMu.RLock).
		owners, truncated = func() (map[[16]byte]uint64, bool) {
			var built map[[16]byte]uint64
			trunc := false
			defer func() {
				echo.mu.Lock()
				if echo.tdsSetUUIDWait == wait {
					echo.tdsSetUUIDWait = nil
				}
				close(wait)
				echo.mu.Unlock()
			}()
			built = make(map[[16]byte]uint64, 64)
			loadErr := false
			whole, rangeErr := integrations.RangeAllRecordedSetRequestsOnly(db, func(name string, load func() (*models.Mock, error)) bool {
				if len(built) >= maxTDSSetUUIDOwners {
					trunc = true
					return false
				}
				mk, err := load()
				if err != nil {
					loadErr = true
					return true
				}
				if mk == nil || mk.Kind != models.GENERIC || len(mk.Spec.GenericRequests) == 0 {
					return true
				}
				raw, ok := recordedPayloadsBytes(mk.Spec.GenericRequests, maxGenericDynamicValBytes)
				if !ok || len(raw) < 8 || (raw[0] != 0x01 && raw[0] != 0x03) {
					return true
				}
				mName := name
				if mName == "" {
					mName = mk.Name
				}
				mh := tdsSetOwnerNameHash(mName)
				extractTDSPayloadUUIDKeys(raw, func(k string) {
					if trunc || len(k) < 32 {
						return
					}
					u16, okU := parseTDSUUID16(k)
					if !okU {
						return
					}
					if prev, exists := built[u16]; !exists {
						if len(built) >= maxTDSSetUUIDOwners {
							trunc = true
							return
						}
						built[u16] = mh
					} else if prev != mh {
						built[u16] = 0
					}
				})
				return true
			})
			afterGen, afterHasGen := integrations.RecordedSetGenOf(db)
			echo.mu.Lock()
			genMatches := (hasGen && afterHasGen && afterGen == recGen) || (!hasGen && echo.epoch == echoEpoch)
			if genMatches && whole && rangeErr == nil && !loadErr {
				echo.tdsSetUUIDOwners = built
				echo.tdsSetUUIDTruncated = trunc
				echo.tdsSetUUIDScanned = true
				echo.tdsSetUUIDGen = recGen
				echo.tdsSetUUIDHasGen = hasGen
			}
			echo.mu.Unlock()
			return built, trunc
		}()
		break
	}
	if truncated {
		return false
	}
	if len(owners) == 0 {
		return false
	}
	candHash := tdsSetOwnerNameHash(candName)
	for _, ks := range needles.knownStrings {
		if u16, okU := parseTDSUUID16(ks); okU {
			if owner, ok := owners[u16]; ok {
				if owner == 0 || candHash == 0 || owner != candHash {
					return true
				}
			}
		}
	}
	return false
}

// newTDSReadUnboundIDChecker returns a lazy predicate deciding whether an
// unbound differing UUID in an MS-TDS SELECT may still match candMock:
// - Outside-of-test recordings defer strictly to the shared outside-recording
// guard (allows unused/boot startup SELECTs before test 1 while refusing
// in-test and between-test gap outside reads).
// - Already-used own recordings refuse unbound differing UUIDs.
// - Own UNUSED recordings answer as released unless a real conflict exists:
// (a) liveVal belongs to another recording in the test or set (e.g. B
// asked before A, or another test's recorded UUID), or
// (b) recVal came from the recorded inbound test request without a
// matching inbound pair (skipped when IndexIncomplete).
//
// This preserves INSERT-then-SELECT when the earlier write could not be bound
// (unread >8 MiB upload, TVP/XML/ntext/bulk, IndexIncomplete, or non-RFC
// sequential GUIDs) while refusing real cross-record/binding conflicts.
func newTDSReadUnboundIDChecker(
	db integrations.MockMemDb,
	candMock *models.Mock,
	tcsMocks []*models.Mock,
	echo *genericDynamicEchoState,
	echoEpoch uint64,
	scopeKey genericDynamicScopeKey,
	hasScope bool,
	opts dynamicval.Options,
) func(recVal, liveVal string, isGUID bool) bool {
	return func(recVal, liveVal string, isGUID bool) bool {
		if candMock == nil || recVal == "" {
			return false
		}
		if db != nil && integrations.IsOutsideEveryTestRecording(db, candMock) && !isGenericOpenTestOwnedMock(db, candMock) {
			return integrations.AllowOutsideRecordingChangedValueWithKind(
				db, candMock, dynamicval.VerdictAppMinted, dynamicval.KindUUID,
				false, false, integrations.OutsideRecordingWriteAllow,
			)
		}
		if db != nil && integrations.IsRecordingUsed(db, candMock) {
			return false
		}
		canMemo := len(tcsMocks) > 0
		memoKey := tdsReadUnboundKey{mock: candMock, recVal: recVal, liveVal: liveVal}
		if canMemo {
			if cached, ok := echo.lookupTDSReadUnboundMemo(scopeKey, hasScope, memoKey); ok {
				return cached
			}
		}
		storeAndReturn := func(v bool) bool {
			if canMemo {
				echo.storeTDSReadUnboundMemo(scopeKey, hasScope, memoKey, v)
			}
			return v
		}

		// When the origin index is complete, refuse if recVal came from the
		// recorded inbound request (a templated pair would already have been
		// accepted by isTDSInboundPairMatch before reaching this checker).
		if !opts.IndexIncomplete && opts.IsKnownValue != nil {
			if recNeedles := buildTDSUUIDNeedles(recVal, isGUID); recNeedles != nil {
				for _, ks := range recNeedles.knownStrings {
					if opts.IsKnownValue(ks) {
						return storeAndReturn(false)
					}
				}
			}
		}

		liveNeedles := buildTDSUUIDNeedles(liveVal, isGUID)
		if liveNeedles == nil {
			return storeAndReturn(true)
		}

		// Refuse when liveVal belongs to another recording in the set.
		// Check set-wide recorded TDS UUIDs even if inbound origin is
		// incomplete (a freshly minted UUID after an unread upload does not
		// appear in another recording, while another test's recorded UUID
		// is a real conflict).
		if !opts.IndexIncomplete && opts.IsKnownRecordedValue != nil {
			knownLive := false
			for _, ks := range liveNeedles.knownStrings {
				if opts.IsKnownRecordedValue(ks) {
					knownLive = true
					break
				}
			}
			if knownLive {
				candSum := echo.getOrBuildTDSOwnSummary(scopeKey, hasScope, candMock)
				if !tdsBytesContainUUID(candSum.reqRaw, liveNeedles) && !tdsBytesContainUUID(candSum.respRaw, liveNeedles) {
					return storeAndReturn(false)
				}
			}
		}
		if tdsSetUUIDBelongsToOtherMock(db, echo, echoEpoch, candMock.Name, liveNeedles) {
			return storeAndReturn(false)
		}

		// Always check other own mocks of the same test (even binary 16-byte
		// GUIDs when no set-wide index is populated): refuses B asked before A.
		answeredOwn := echo.answeredOwnMocksSnapshot(scopeKey, hasScope)
		ownMocks := make([]*models.Mock, 0, len(tcsMocks)+len(answeredOwn))
		seenPtrs := make(map[*models.Mock]struct{}, len(tcsMocks)+len(answeredOwn))
		seenNames := make(map[string]struct{}, len(tcsMocks)+len(answeredOwn))
		appendOwn := func(list []*models.Mock) {
			for _, m := range list {
				if m == nil || m.Kind != models.GENERIC {
					continue
				}
				if db != nil && m != candMock && integrations.IsOutsideEveryTestRecording(db, m) {
					continue
				}
				if _, dup := seenPtrs[m]; dup {
					continue
				}
				seenPtrs[m] = struct{}{}
				if m.Name != "" {
					if _, dup := seenNames[m.Name]; dup {
						continue
					}
					seenNames[m.Name] = struct{}{}
				}
				ownMocks = append(ownMocks, m)
			}
		}
		appendOwn(answeredOwn)
		appendOwn(tcsMocks)
		for _, m := range ownMocks {
			if m == candMock || (candMock.Name != "" && m.Name == candMock.Name) {
				continue
			}
			sum := echo.getOrBuildTDSOwnSummary(scopeKey, hasScope, m)
			if tdsBytesContainUUID(sum.reqRaw, liveNeedles) || tdsBytesContainUUID(sum.respRaw, liveNeedles) {
				return storeAndReturn(false)
			}
		}

		return storeAndReturn(true)
	}
}
