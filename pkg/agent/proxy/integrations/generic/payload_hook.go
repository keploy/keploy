package generic

import (
	"encoding/base64"
	"encoding/binary"
	"sync/atomic"
	"unicode/utf16"

	"go.keploy.io/server/v3/pkg/agent/proxy/integrations/util"
	"go.keploy.io/server/v3/pkg/models"
)

// PayloadHook optionally transforms a live request payload message before
// comparison, returning (transformed, true) when a deterministic matchable
// form is available.
type PayloadHook func(kind models.Kind, msg models.OutputBinary) (models.OutputBinary, bool)

var registeredPayloadHook atomic.Pointer[PayloadHook]

// SetPayloadHook installs (or clears, when fn is nil) the optional payload
// hook used during Generic replay matching.
func SetPayloadHook(fn PayloadHook) {
	if fn == nil {
		registeredPayloadHook.Store(nil)
		return
	}
	registeredPayloadHook.Store(&fn)
}

func hasPayloadHook() bool {
	p := registeredPayloadHook.Load()
	return p != nil && *p != nil
}

func applyGenericPayloadHook(raw []byte) ([]byte, bool) {
	p := registeredPayloadHook.Load()
	if p == nil || *p == nil || len(raw) == 0 {
		return nil, false
	}
	msg := models.OutputBinary{
		Type: binaryPayload,
		Data: base64.StdEncoding.EncodeToString(raw),
	}
	out, ok := (*p)(models.GENERIC, msg)
	if !ok || out.Data == "" || out.Data == msg.Data {
		return nil, false
	}
	if out.Type == models.String || out.Type == "string" {
		return []byte(out.Data), true
	}
	dec, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil || len(dec) == 0 {
		return nil, false
	}
	return dec, true
}

func decodeTDSLogin7UTF16Slot(body []byte, loginLen, offPos int, xorPwd bool) (string, bool) {
	off := int(binary.LittleEndian.Uint16(body[offPos : offPos+2]))
	cnt := int(binary.LittleEndian.Uint16(body[offPos+2 : offPos+4]))
	nBytes := cnt * 2
	if nBytes == 0 {
		return "", true
	}
	if off < 86 || off+nBytes > loginLen {
		return "", false
	}
	raw := body[off : off+nBytes]
	u16 := make([]uint16, cnt)
	for i := 0; i < cnt; i++ {
		lo, hi := raw[i*2], raw[i*2+1]
		if xorPwd {
			lo = ((lo ^ 0xa5) << 4) | ((lo ^ 0xa5) >> 4)
			hi = ((hi ^ 0xa5) << 4) | ((hi ^ 0xa5) >> 4)
		}
		u16[i] = uint16(lo) | uint16(hi)<<8
	}
	return string(utf16.Decode(u16)), true
}

func tdsLogin7PasswordNoisyWithNC(raw []byte, nc *util.NoiseChecker) bool {
	if nc == nil || len(raw) < 8+86 || raw[0] != 0x10 || raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 8+86 || pktLen > len(raw) || (raw[1]&0x01 != 0 && pktLen != len(raw)) {
		return false
	}
	body := raw[8:pktLen]
	loginLen := int(binary.LittleEndian.Uint32(body[0:4]))
	if loginLen < 86 || loginLen > len(body) {
		return false
	}
	pwd, okP := decodeTDSLogin7UTF16Slot(body, loginLen, 44, true)
	if okP && pwd != "" && nc.IsNoisy(pwd) {
		return true
	}
	if loginLen >= 94 {
		if cp, okC := decodeTDSLogin7UTF16Slot(body, loginLen, 86, true); okC && cp != "" && nc.IsNoisy(cp) {
			return true
		}
	}
	return false
}

// tdsLogin7OnlyPasswordNoisy reports whether raw is a valid TDS Login7 packet
// whose password slot accounts for every entry in noise, while all other
// identifying slots carry no noise.
func tdsLogin7OnlyPasswordNoisy(raw []byte, noise []string) bool {
	if len(raw) < 8+86 || raw[0] != 0x10 || raw[4] != 0x00 || raw[5] != 0x00 || raw[7] != 0x00 || (raw[1]&^0x1b) != 0 {
		return false
	}
	pktLen := int(binary.BigEndian.Uint16(raw[2:4]))
	if pktLen < 8+86 || pktLen > len(raw) || (raw[1]&0x01 != 0 && pktLen != len(raw)) {
		return false
	}
	body := raw[8:pktLen]
	loginLen := int(binary.LittleEndian.Uint32(body[0:4]))
	if loginLen < 86 || loginLen > len(body) {
		return false
	}
	pwd, okP := decodeTDSLogin7UTF16Slot(body, loginLen, 44, true)
	if !okP || pwd == "" {
		return false
	}
	changePwd := ""
	if loginLen >= 94 {
		cp, okC := decodeTDSLogin7UTF16Slot(body, loginLen, 86, true)
		if !okC {
			return false
		}
		changePwd = cp
	}
	nc := util.NewNoiseChecker(noise)
	if nc == nil || (!nc.IsNoisy(pwd) && (changePwd == "" || !nc.IsNoisy(changePwd))) {
		return false
	}
	for _, pat := range noise {
		if pat == "" {
			continue
		}
		one := util.NewNoiseChecker([]string{pat})
		if one == nil || (!one.IsNoisy(pwd) && (changePwd == "" || !one.IsNoisy(changePwd))) {
			return false
		}
	}
	for _, slot := range []int{40, 48, 52, 60, 64, 68, 82} {
		val, okS := decodeTDSLogin7UTF16Slot(body, loginLen, slot, false)
		if !okS {
			return false
		}
		if val != "" && nc.IsNoisy(val) {
			return false
		}
	}
	sspiOff := int(binary.LittleEndian.Uint16(body[78:80]))
	sspiLen := int(binary.LittleEndian.Uint16(body[80:82]))
	if sspiLen > 0 {
		if sspiOff < 86 || sspiOff+sspiLen > loginLen {
			return false
		}
		if nc.IsNoisy(string(body[sspiOff : sspiOff+sspiLen])) {
			return false
		}
	}
	return true
}
