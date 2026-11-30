package utils

import "testing"

// DockerRunOptionsEnd stops at docker run's image (or its `--`), as docker's
// own flag parser does (pflag, interspersed off): every flag form before it
// is docker's, and nothing after it is.
func TestDockerRunOptionsEndStopsAtTheImage(t *testing.T) {
	for _, tc := range []struct {
		name, cmd, rest string
	}{
		{"space value", "docker run -p 8080:80 --network shop img:1 go test -p 1 ./...", "img:1 go test -p 1 ./..."},
		{"equals value", "docker run --name=app --publish=8080:80 -e=A=1 img go test -p 1", "img go test -p 1"},
		{"boolean long flags", "docker run --rm --init --privileged --read-only --sig-proxy=false img -p 1", "img -p 1"},
		{"combined short booleans", "docker run -it -d img sh -c 'go test -p 1'", "img sh -c 'go test -p 1'"},
		{"combined short ending in a value flag", "docker run -ip 8080:80 img -p 1", "img -p 1"},
		{"short flag with its value attached", "docker run -p8080:80 -eA=1 img -p 1", "img -p 1"},
		{"short value flag that looks like a word", "docker run -w /app -u 1000 -v /a:/b -h host -l k=v -m 1g -c 2 -a stdout img -p 1", "img -p 1"},
		{"a value that starts with a dash", "docker run --entrypoint -x -e -p img go", "img go"},
		{"end of options marker", "docker run --rm -- img -p 1", "-- img -p 1"},
		{"registry, port, digest", "docker run --rm localhost:5000/team/app@sha256:0123abcd -p 1", "localhost:5000/team/app@sha256:0123abcd -p 1"},
		{"container run", "docker container run --rm img -p 1", "img -p 1"},
		{"sudo with its own flags", "sudo -E -u root docker run --rm img -p 1", "img -p 1"},
		{"global docker flags", "docker --context ctx -H unix:///s run --rm img -p 1", "img -p 1"},
		{"podman", "podman run --replace --rm img -p 1", "img -p 1"},
		{"quoted value", `docker run -e "GOFLAGS=-p 1" --label 'a b' img -p 1`, "img -p 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			end := DockerRunOptionsEnd(tc.cmd)
			if end < 0 {
				t.Fatalf("DockerRunOptionsEnd(%q) = %d, want the image's offset", tc.cmd, end)
			}
			if got := tc.cmd[end:]; got != tc.rest {
				t.Fatalf("DockerRunOptionsEnd(%q) leaves %q after the options, want %q", tc.cmd, got, tc.rest)
			}
		})
	}
	// No image: every word is an option.
	if cmd := "docker run --rm -p 1:1"; DockerRunOptionsEnd(cmd) != len(cmd) {
		t.Fatalf("a command with no image ends its options at its end")
	}
	// Not a docker run, or one the shell would not parse: no boundary.
	for _, cmd := range []string{"docker compose up -p proj", "go test -p 1", `docker run -e "A img`, "docker start app"} {
		if end := DockerRunOptionsEnd(cmd); end != -1 {
			t.Fatalf("DockerRunOptionsEnd(%q) = %d, want -1", cmd, end)
		}
	}
}
