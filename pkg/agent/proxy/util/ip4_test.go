package util

import (
	"fmt"
	"strconv"
	"testing"
)

func TestToIP4AddressStr(t *testing.T) {
	tests := []struct {
		name string
		ip   uint32
		want string
	}{
		{"unspecified", 0x00000000, "0.0.0.0"},
		{"loopback", 0x7f000001, "127.0.0.1"},
		{"private", 0xc0a80101, "192.168.1.1"},
		{"broadcast", 0xffffffff, "255.255.255.255"},
		{"single high octet", 0x01000000, "1.0.0.0"},
		{"single low octet", 0x00000001, "0.0.0.1"},
		{"middle octets", 0x00010203, "0.1.2.3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ToIP4AddressStr(tt.ip); got != tt.want {
				t.Errorf("ToIP4AddressStr(%#08x) = %q, want %q", tt.ip, got, tt.want)
			}
		})
	}
}

// Every uint32 must read the octets in the layout the eBPF map uses
// (a<<24 | b<<16 | c<<8 | d), including addresses with zero octets in the
// middle.
func TestToIP4AddressStrMatchesOctetLayout(t *testing.T) {
	for _, ip := range []uint32{
		0x7f000001, 0x08080808, 0x01010101, 0xc0a80001, 0xfe0180c0,
		0x0000ffff, 0xff000000, 0x0a000001,
	} {
		want := fmt.Sprintf("%d.%d.%d.%d", byte(ip>>24), byte(ip>>16), byte(ip>>8), byte(ip))
		if got := ToIP4AddressStr(ip); got != want {
			t.Errorf("ToIP4AddressStr(%#08x) = %q, want %q", ip, got, want)
		}
	}
}

func BenchmarkToIP4AddressStr(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = ToIP4AddressStr(0xc0a80101)
	}
}

// oldToIP4AddressStr is the pre-fix implementation, kept to measure what the
// change replaces.
func BenchmarkToIP4AddressStrOld(b *testing.B) {
	for i := 0; i < b.N; i++ {
		_ = oldToIP4AddressStr(0xc0a80101)
	}
}

func oldToIP4AddressStr(ip uint32) string {
	ipBinary := fmt.Sprintf("%032b", ip)
	firstByte, _ := strconv.ParseUint(ipBinary[0:8], 2, 64)
	secondByte, _ := strconv.ParseUint(ipBinary[8:16], 2, 64)
	thirdByte, _ := strconv.ParseUint(ipBinary[16:24], 2, 64)
	fourthByte, _ := strconv.ParseUint(ipBinary[24:32], 2, 64)
	return fmt.Sprintf("%d.%d.%d.%d", firstByte, secondByte, thirdByte, fourthByte)
}
