package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestUnhealthy(t *testing.T) {
	t.Run("reads the ports of a running container from its image with no raw sockets, like the app", func(t *testing.T) {
		log := fakeDocker(t, false)
		t.Setenv("STATE", "running 0 false 0")
		m := New(Config{Name: "aja", AppImage: "ghcr.io/example/aja:1.2.0"})

		m.unhealthy("aja-next", errors.New("no answer"))

		got := calls(t, log)
		helper := indexOf(got, "run --rm --network container:aja-next")
		// The helper runs code of the image on the network of the apps: with raw
		// sockets it could pretend to be the API and read the tokens sent to it.
		if helper < 0 || !strings.Contains(got[helper], "--cap-drop NET_RAW") {
			t.Errorf("want the helper with --cap-drop NET_RAW, got calls:\n%s", strings.Join(got, "\n"))
		}
	})
}

func TestListeningPorts(t *testing.T) {
	table := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 2 1 0000000000000000 100 0 0 10 0
   2: 0B00120A:0BB8 0A00120A:D2F4 01 00000000:00000000 00:00000000 00000000  1000        0 3 1 0000000000000000 20 4 30 10 -1
  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:0BB8 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 4 1 0000000000000000 100 0 0 10 0`

	ports := listeningPorts(table)

	if !slices.Equal(ports, []int{3000, 8080}) {
		t.Errorf("listeningPorts = %v, want [3000 8080]: the listening ports once each, not the open connection", ports)
	}
}
