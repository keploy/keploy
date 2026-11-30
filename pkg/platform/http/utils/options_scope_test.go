package utils

import (
	"reflect"
	"testing"

	"go.keploy.io/server/v3/pkg/models"
)

// What the app's own command (after the image) says is the app's: a
// `go test -p 1` there is the test command's parallelism, not a port, and
// an argument spelled like --network, --add-host or --dns is the app's too.
// Taken out, the command the container ran was not the user's, and keploy's
// proven exec refused every `docker run ... go test -p 1`.
func TestExtractorsLeaveTheContainersCommandAlone(t *testing.T) {
	cmd := "docker run --rm -p 8080:80 --network shop --add-host db:10.0.0.2 --dns 10.0.0.53 --name app img:1 " +
		"go test -mod=vendor -p 1 ./... -args --network x --add-host y:1.2.3.4 --dns 9.9.9.9 --publish 1:1"
	cleaned, ports, networks := ExtractDockerFlags(cmd)
	cleaned, hosts := ExtractAddHosts(cleaned)
	cleaned, dns := ExtractDNSFlags(cleaned)
	want := "docker run --rm --name app img:1 go test -mod=vendor -p 1 ./... -args --network x --add-host y:1.2.3.4 --dns 9.9.9.9 --publish 1:1"
	if cleaned != want {
		t.Fatalf("cleaned\n %q\nwant\n %q", cleaned, want)
	}
	if !reflect.DeepEqual(ports, []string{"-p 8080:80"}) || !reflect.DeepEqual(networks, []string{"shop"}) {
		t.Fatalf("ports %q networks %q, want only docker run's own", ports, networks)
	}
	if !reflect.DeepEqual(hosts, []string{"db:10.0.0.2"}) || !reflect.DeepEqual(dns, models.AppDNS{Servers: []string{"10.0.0.53"}}) {
		t.Fatalf("hosts %q dns %+v, want only docker run's own", hosts, dns)
	}
	// A command keploy cannot split (not a docker run) is read whole, as before.
	if c, p, _ := ExtractDockerFlags("docker start -p 1 app"); c != "docker start app" || len(p) != 1 {
		t.Fatalf("an unsplit command: %q %q", c, p)
	}
}
