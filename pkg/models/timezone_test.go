package models

import (
	"bytes"
	"encoding/gob"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNormalizeIANAZone(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"UTC", "UTC"},
		{"Etc/UTC", "UTC"},
		{":UTC", "UTC"},
		{":Asia/Kolkata", "Asia/Kolkata"},
		{"Asia/Kolkata", "Asia/Kolkata"},
		{"America/New_York", "America/New_York"},
		{"/usr/share/zoneinfo/Asia/Kolkata", "Asia/Kolkata"},
		{"/var/db/timezone/zoneinfo/America/New_York", "America/New_York"},
		{"/private/var/db/timezone/zoneinfo/Asia/Kolkata", "Asia/Kolkata"},
		{"/private/var/db/timezone/zoneinfo/Etc/UTC", "UTC"},
		{"", ""},
		{"Local", ""},
		{"+05:30", ""},
		{"-04:00", ""},
		{"+00:00", ""},
		{"0530", ""},
		{"UTC+5", ""},
		{"IST-5:30", ""},
		{"/etc/localtime", ""},
		{"../etc/passwd", ""},
		{"Not/A_Real_Zone", ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := NormalizeIANAZone(tc.in); got != tc.want {
				t.Fatalf("NormalizeIANAZone(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestOriginTimezoneTravelsAndIsNeverPersisted(t *testing.T) {
	o := &Origin{Clock: "proxy:run-1", Comm: "app", Exe: "./app", Timezone: "UTC"}

	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&Mock{Name: "m-1", Origin: o}); err != nil {
		t.Fatal(err)
	}
	var back Mock
	if err := gob.NewDecoder(&buf).Decode(&back); err != nil {
		t.Fatal(err)
	}
	if back.Origin == nil || back.Origin.Timezone != "UTC" {
		t.Fatalf("gob lost Origin.Timezone: got %+v", back.Origin)
	}

	cp := (&Mock{Name: "m-1", Origin: o}).DeepCopy()
	if cp.Origin == nil || cp.Origin.Timezone != "UTC" {
		t.Fatalf("DeepCopy lost Origin.Timezone: got %+v", cp.Origin)
	}

	if p := o.Persisted(); p == nil || *p != (Origin{Clock: "proxy:run-1", Comm: "app", Exe: "./app"}) {
		t.Fatalf("Persisted kept Timezone or dropped fields: got %+v", p)
	}
	if p := (&Origin{Timezone: "UTC"}).Persisted(); p != nil {
		t.Fatalf("Persisted of timezone-only origin = %+v; want nil", p)
	}

	y, err := yaml.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y), "UTC") || strings.Contains(string(y), "timezone") {
		t.Fatalf("YAML serialized transient Timezone:\n%s", y)
	}
	j, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(j), "UTC") || strings.Contains(string(j), "timezone") {
		t.Fatalf("JSON serialized transient Timezone: %s", j)
	}
}
