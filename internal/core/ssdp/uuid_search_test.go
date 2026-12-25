package ssdp

import (
	"net"
	"strings"
	"testing"
	"time"
)

func TestBroadcasterHandlesUUIDSearchTarget(t *testing.T) {
	b := NewBroadcaster(Config{
		ServerID: "srv-uuid-42",
		Host:     "127.0.0.1",
		Port:     8096,
	})

	srvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer srvConn.Close()

	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	clientAddr := client.LocalAddr().(*net.UDPAddr)

	// Non-matching UUID must be ignored.
	wrongUUID := []byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: uuid:other-server\r\n\r\n")
	b.handlePacket(srvConn, clientAddr, wrongUUID)
	_ = client.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	buf := make([]byte, 2048)
	if n, _, readErr := client.ReadFromUDP(buf); readErr == nil {
		t.Fatalf("expected no response for wrong UUID, got:\n%s", string(buf[:n]))
	}

	// Matching UUID (case-insensitive) must respond with ST: uuid:<ServerID> and USN: uuid:<ServerID>.
	matchUUID := []byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: UUID:SRV-UUID-42\r\n\r\n")
	b.handlePacket(srvConn, clientAddr, matchUUID)
	_ = client.SetReadDeadline(time.Now().Add(1 * time.Second))
	n, _, err := client.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("expected 200 OK for uuid:<ServerID>, got err=%v", err)
	}
	resp := string(buf[:n])
	for _, want := range []string{
		"HTTP/1.1 200 OK\r\n",
		"ST: uuid:srv-uuid-42\r\n",
		"USN: uuid:srv-uuid-42\r\n",
	} {
		if !strings.Contains(resp, want) {
			t.Fatalf("UUID M-SEARCH response missing %q:\n%s", want, resp)
		}
	}
}
