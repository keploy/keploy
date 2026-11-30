package models

import (
	"strings"
	"time"
)

// NormalizeIANAZone validates and normalizes raw to a canonical IANA time zone
// name suitable for mappings.yaml (models.Mapping.Timezone) and TZ=<name>.
// Fixed numeric offsets (e.g. "+05:30"), "Local", POSIX rules, relative paths,
// and unparseable values are rejected and return "".
func NormalizeIANAZone(raw string) string {
	name := strings.TrimPrefix(raw, ":")
	if zn := ZoneinfoName(name); zn != "" {
		name = zn
	}
	switch name {
	case "", "Local":
		return ""
	case "UTC", "Etc/UTC":
		return "UTC"
	}
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") || strings.Contains(name, "..") {
		return ""
	}
	if name[0] >= '0' && name[0] <= '9' {
		return ""
	}
	if strings.ContainsAny(name, " \t\r\n:") {
		return ""
	}
	if _, err := time.LoadLocation(name); err != nil {
		return ""
	}
	return name
}
