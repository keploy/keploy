package utils

import "testing"

func TestIsCloudMetadataEndpoint(t *testing.T) {
	yes := []string{
		"169.254.169.254",
		"169.254.169.254:80",
		"169.254.170.2:80",
		"169.254.170.23:80",
		"fd00:ec2::254",
		"[fd00:ec2::254]:80",
		"[FD00:EC2::254]:80",
		"fd00:ec2::254%eth0",
		"[fd00:ec2::254%eth0]:80",
		"http://[fd00:ec2::254%25eth0]/latest/api/token",
		"http://[fd00:ec2::254%eth0]/latest/api/token",
		"http://user@[fd00:ec2::254%eth0]?foo=bar",
		"[fd00:ec2::23]:80",
		"::ffff:169.254.169.254",
		"::ffff:a9fe:a9fe",
		"[::ffff:169.254.169.254]:80",
		"[::ffff:169.254.169.254%eth0]:80",
		"[::ffff:169.254.169.254%25eth0]:80",
		"metadata.google.internal",
		"metadata.google.internal.",
		"METADATA.GOOGLE.INTERNAL.:80",
		"metadata.goog",
		"metadata.goog.:80",
		"http://169.254.169.254/latest/api/token",
		"fd20:ce::254",
		"[fd20:ce::254]:80",
		"[FD20:CE::254%eth0]:80",
		"100.100.100.200",
		"100.100.100.200:80",
		"http://100.100.100.200/latest/meta-data/",
		"::ffff:100.100.100.200",
	}
	for _, in := range yes {
		if !IsCloudMetadataEndpoint(in) {
			t.Errorf("IsCloudMetadataEndpoint(%q) = false, want true", in)
		}
	}

	no := []string{
		"",
		"127.0.0.1:8080",
		"10.0.0.1:80",
		"169.255.169.254",
		"169.254.171.10",
		"169.254.171.10:443",
		"169.254.1.2",
		"169.254.1.2:8080",
		"fd00:ec2:80::1",
		"[fd00:ec2:80::1]:443",
		"fd00:ec3::254",
		"fd20:ce::255",
		"100.100.100.201",
		"api.example.com:443",
		"not-metadata.google.internal",
	}
	for _, in := range no {
		if IsCloudMetadataEndpoint(in) {
			t.Errorf("IsCloudMetadataEndpoint(%q) = true, want false", in)
		}
	}
}
