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
)

type tdsRPCParam struct {
	name   string
	isNull bool
	val    string
}

type tdsRPCRequest struct {
	procID   uint16
	procName string
	params   []tdsRPCParam
}

var (
	tdsParamDeclSizeRe = regexp.MustCompile(`(?i)\b(n?var(?:char|binary)|n?char|binary)\s*\(\s*\d+\s*\)`)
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
			p.val = strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 'g', -1, 32)
			pos += 4
		case 0x3e: // FLT8TYPE
			if pos+8 > len(rpcBody) {
				return tdsRPCRequest{}, false
			}
			p.val = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 'g', -1, 64)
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
				p.val = strconv.FormatFloat(float64(math.Float32frombits(binary.LittleEndian.Uint32(rpcBody[pos:pos+4]))), 'g', -1, 32)
			case 8:
				p.val = strconv.FormatFloat(math.Float64frombits(binary.LittleEndian.Uint64(rpcBody[pos:pos+8])), 'g', -1, 64)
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
	kind tdsSQLTokKind
	text string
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
		// Line comment -- ...
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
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
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokString, text: sb.String()})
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
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i]})
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '@' || c == '#' || c == '$' || c == '.' {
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
			toks = append(toks, tdsSQLTok{kind: tdsSQLTokWord, text: sql[start:i]})
			continue
		}
		toks = append(toks, tdsSQLTok{kind: tdsSQLTokPunct, text: sql[i : i+1]})
		i++
	}
	return toks, len(toks) > 0
}

func matchTDSSQLStatement(sess *dynamicMatchSession, recSQL, liveSQL string) genericMatchVerdict {
	if recSQL == liveSQL {
		sess.noteEqualLeaf("tds_sql", liveSQL)
		return sameVerdict()
	}
	rToks, okR := tokenizeTDSSQL(recSQL)
	lToks, okL := tokenizeTDSSQL(liveSQL)
	if okR && okL && len(rToks) == len(lToks) {
		for i := range rToks {
			if sess.canceled() {
				return genericMatchVerdict{}
			}
			rt, lt := rToks[i], lToks[i]
			if rt.kind != lt.kind {
				return refuseGeneric(reasonKeyMismatch, "tds_sql")
			}
			if rt.text == lt.text {
				if rt.kind != tdsSQLTokPunct {
					sess.noteEqualLeaf("tds_sql", lt.text)
				}
				continue
			}
			switch rt.kind {
			case tdsSQLTokPunct:
				return refuseGeneric(reasonKeyMismatch, "tds_sql")
			case tdsSQLTokString:
				if v := matchTDSBoundParamValue(sess, "tds_sql_literal", rt.text, lt.text); v.isRefused() {
					return v
				}
			case tdsSQLTokWord:
				if strings.EqualFold(rt.text, lt.text) {
					sess.noteEqualLeaf("tds_sql", lt.text)
					continue
				}
				if isPlainNumericWord(rt.text) && isPlainNumericWord(lt.text) {
					if v := matchTDSBoundParamValue(sess, "tds_sql_number", rt.text, lt.text); v.isRefused() {
						return v
					}
					continue
				}
				return refuseGeneric(reasonCommand, "tds_sql")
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

func matchTDSBoundParamValue(sess *dynamicMatchSession, fieldName, recVal, liveVal string) genericMatchVerdict {
	rt := bytes.TrimSpace([]byte(recVal))
	lt := bytes.TrimSpace([]byte(liveVal))
	if looksLikeJSONContainer(rt) && looksLikeJSONContainer(lt) && json.Valid(rt) && json.Valid(lt) {
		return matchJSONBytes(sess, rt, lt)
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

// matchTDSPackets compares MS-TDS 0x01 (SQL_BATCH) and 0x03 (RPC Request)
// frames structurally so changed customer/payer/value parameters in UTF-16LE
// SQL Server queries are refused while dynamic timestamps/UUIDs and varying
// nvarchar(N) declaration sizes serve cleanly.
func matchTDSPackets(sess *dynamicMatchSession, recRaw, liveRaw []byte) (bool, genericMatchVerdict) {
	recIsBatchOrRPC := len(recRaw) >= 8 && (recRaw[0] == 0x01 || recRaw[0] == 0x03)
	liveIsBatchOrRPC := len(liveRaw) >= 8 && (liveRaw[0] == 0x01 || liveRaw[0] == 0x03)
	if !recIsBatchOrRPC || !liveIsBatchOrRPC {
		return false, genericMatchVerdict{}
	}
	recType, recPayload, recOK := reassembleTDSPacket(recRaw)
	liveType, livePayload, liveOK := reassembleTDSPacket(liveRaw)
	if !recOK || !liveOK {
		// Preserve existing binary fallback for truncated or unparseable frames.
		return false, genericMatchVerdict{}
	}
	if recType != liveType {
		return true, refuseGeneric(reasonCommand, "tds_packet_type")
	}
	if recType == 0x01 {
		rSQL, okR := decodeUTF16LEString(skipTDSAllHeaders(recPayload))
		lSQL, okL := decodeUTF16LEString(skipTDSAllHeaders(livePayload))
		if !okR || !okL || !isPlausibleTDSSQLText(rSQL) || !isPlausibleTDSSQLText(lSQL) {
			return false, genericMatchVerdict{}
		}
		if !isTDSSetOrUseOnlyBatch(lSQL) {
			sess.strictWriteCommand = true
		}
		return true, matchTDSSQLStatement(sess, rSQL, lSQL)
	}
	// RPC Request (0x03).
	recRPC, okR := parseTDSRPCRequest(recPayload)
	liveRPC, okL := parseTDSRPCRequest(livePayload)
	if !okR || !okL {
		return false, genericMatchVerdict{}
	}
	if recRPC.procID != liveRPC.procID ||
		(recRPC.procID == 0 && !strings.EqualFold(recRPC.procName, liveRPC.procName)) {
		return true, refuseGeneric(reasonCommand, "tds_rpc_proc")
	}
	if len(recRPC.params) != len(liveRPC.params) {
		return true, refuseGeneric(reasonItemCount, "tds_rpc_param_count")
	}
	stmtIdx, declIdx := -1, -1
	switch recRPC.procID {
	case 10: // sp_executesql: param 0 = @stmt, param 1 = @params
		if len(recRPC.params) >= 1 {
			stmtIdx = 0
		}
		if len(recRPC.params) >= 2 {
			declIdx = 1
		}
	case 11, 13: // sp_prepare, sp_prepexec: param 0 = @handle, param 1 = @params, param 2 = @stmt
		if len(recRPC.params) >= 2 {
			declIdx = 1
		}
		if len(recRPC.params) >= 3 {
			stmtIdx = 2
		}
	}
	// Judge bound parameters strictly for SQL statements, sp_execute, and named
	// stored procedures so customer/payer changes (e.g. payer-01 -> other-02)
	// are refused while dynamic timestamps, UUIDs, and epochs serve cleanly.
	if recRPC.procID != 15 {
		sess.strictWriteCommand = true
	}
	for i := range recRPC.params {
		if sess.canceled() {
			return true, genericMatchVerdict{}
		}
		rp, lp := recRPC.params[i], liveRPC.params[i]
		if i == stmtIdx {
			if rp.isNull != lp.isNull {
				return true, refuseGeneric(reasonDynamicVal, "tds_sql")
			}
			if !rp.isNull {
				if v := matchTDSSQLStatement(sess, rp.val, lp.val); v.isRefused() {
					return true, v
				}
			}
			continue
		}
		if i == declIdx {
			if rp.isNull != lp.isNull {
				return true, refuseGeneric(reasonKeyMismatch, "tds_param_decl")
			}
			if !rp.isNull {
				if normalizeTDSParamDeclSizes(rp.val) != normalizeTDSParamDeclSizes(lp.val) {
					return true, refuseGeneric(reasonKeyMismatch, "tds_param_decl")
				}
				sess.noteEqualLeaf("tds_param_decl", lp.val)
			}
			continue
		}
		if (recRPC.procID == 12 || recRPC.procID == 15) && i == 0 {
			if rp.isNull != lp.isNull || rp.val != lp.val {
				return true, refuseGeneric(reasonCommand, "tds_rpc_handle")
			}
			sess.noteEqualLeaf("tds_handle", lp.val)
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
		fieldName := strings.TrimPrefix(lp.name, "@")
		if fieldName == "" {
			fieldName = strings.TrimPrefix(rp.name, "@")
		}
		if fieldName == "" {
			fieldName = fmt.Sprintf("tds_param_%d", i)
		}
		if rp.isNull != lp.isNull {
			return true, refuseGeneric(reasonDynamicVal, fieldName)
		}
		if rp.isNull && lp.isNull {
			continue
		}
		if rp.val == lp.val {
			sess.noteEqualLeaf(fieldName, lp.val)
			continue
		}
		if v := matchTDSBoundParamValue(sess, fieldName, rp.val, lp.val); v.isRefused() {
			return true, v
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
