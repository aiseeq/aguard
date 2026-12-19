package track

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func connectorDatagram(what uint32, data func([]byte)) []byte {
	b := make([]byte, 20+16+32)
	binary.LittleEndian.PutUint32(b[0:], uint32(len(b)))
	binary.LittleEndian.PutUint32(b[20+16:], what)
	if data != nil {
		data(b[20+16+16:])
	}
	return b
}

func TestConnectorFilter(t *testing.T) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])

	filters := connectorFilterProgram()
	prog := unix.SockFprog{Len: uint16(len(filters)), Filter: &filters[0]}
	if err := unix.SetsockoptSockFprog(pair[1], unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &prog); err != nil {
		t.Fatalf("attach filter to socketpair: %v", err)
	}
	timeout := unix.Timeval{Usec: 50_000}
	if err := unix.SetsockoptTimeval(pair[1], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &timeout); err != nil {
		t.Fatal(err)
	}

	fork := func(childPID, childTGID uint32) []byte {
		return connectorDatagram(procEvFork, func(d []byte) {
			binary.LittleEndian.PutUint32(d[8:], childPID)
			binary.LittleEndian.PutUint32(d[12:], childTGID)
		})
	}
	exit := func(pid, tgid uint32) []byte {
		return connectorDatagram(procEvExit, func(d []byte) {
			binary.LittleEndian.PutUint32(d[0:], pid)
			binary.LittleEndian.PutUint32(d[4:], tgid)
		})
	}
	tests := []struct {
		name string
		msg  []byte
		want bool
	}{
		{"subscription reply", connectorDatagram(procEvNone, nil), true},
		{"process fork", fork(42, 42), true},
		{"exec", connectorDatagram(procEvExec, nil), true},
		{"process exit", exit(42, 42), true},
		{"thread fork", fork(42, 41), false},
		{"thread exit", exit(42, 41), false},
		{"uid", connectorDatagram(0x4, nil), false},
		{"comm", connectorDatagram(0x100, nil), false},
		{"sid", connectorDatagram(0x80, nil), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := unix.Write(pair[0], tt.msg); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(tt.msg)+1)
			n, _, err := unix.Recvfrom(pair[1], buf, 0)
			if tt.want {
				if err != nil {
					t.Fatalf("receive kept datagram: %v", err)
				}
				if !bytes.Equal(buf[:n], tt.msg) {
					t.Fatalf("received %d bytes, want original %d-byte datagram", n, len(tt.msg))
				}
				return
			}
			if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
				t.Fatalf("receive dropped datagram: got n=%d err=%v, want timeout", n, err)
			}
		})
	}
}

func TestFilterConnectorWarnsOnAttachFailure(t *testing.T) {
	var logs bytes.Buffer
	FilterConnector(-1, slog.New(slog.NewTextHandler(&logs, nil)))
	if !strings.Contains(logs.String(), "SO_ATTACH_FILTER не установлен") {
		t.Fatalf("attach failure warning missing: %s", logs.String())
	}
}
