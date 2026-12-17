//go:build unix || windows

package connect

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"testing"

	"src.agwa.name/tlshacks"
)

// A ClientHello record of Go's own crypto/tls, which sends no GREASE values.
func captureTestGoClientHelloRecord(t *testing.T) []byte {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	handshakeErrs := make(chan error, 1)
	go func() {
		client := tls.Client(clientConn, &tls.Config{
			ServerName: testTlsHelloServerName,
			NextProtos: []string{"h2", "http/1.1"},
		})
		handshakeErrs <- client.HandshakeContext(t.Context())
	}()
	header := make([]byte, 5)
	if _, err := io.ReadFull(serverConn, header); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, int(binary.BigEndian.Uint16(header[3:5])))
	if _, err := io.ReadFull(serverConn, body); err != nil {
		t.Fatal(err)
	}
	serverConn.Close()
	if err := <-handshakeErrs; err == nil {
		t.Fatal("a handshake completed against a peer that only read")
	}
	return append(header, body...)
}

// The parse without tlshacks' name tables reads every hello as tlshacks reads
// it, apart from what nothing reads: the same version, random, session id,
// cipher suite codes and GREASE flags, compression methods, extension types,
// GREASE flags and data, server name, protocols and SCT request, and so the
// same JA3. The fragmenting dialer still finds the server name's span.
func TestUnmarshalClientHelloMatchesTlshacksWithoutNameTables(t *testing.T) {
	for _, c := range []struct {
		name   string
		record []byte
	}{
		{name: "chrome", record: captureTestChromeClientHelloRecord(t)},
		{name: "go", record: captureTestGoClientHelloRecord(t)},
	} {
		handshake := c.record[5:]
		ours, meta := UnmarshalClientHello(handshake)
		theirs := tlshacks.UnmarshalClientHello(handshake)
		if ours == nil || meta == nil || theirs == nil {
			t.Fatalf("%s: the hello does not parse", c.name)
		}

		if ours.Version != theirs.Version || !reflect.DeepEqual(ours.Random, theirs.Random) || !reflect.DeepEqual(ours.SessionID, theirs.SessionID) {
			t.Errorf("%s: version, random or session id differ", c.name)
		}
		if len(ours.CipherSuites) != len(theirs.CipherSuites) {
			t.Fatalf("%s: %d cipher suites, tlshacks reads %d", c.name, len(ours.CipherSuites), len(theirs.CipherSuites))
		}
		greaseCount := 0
		for i, suite := range ours.CipherSuites {
			if suite.Code != theirs.CipherSuites[i].Code || suite.Grease != theirs.CipherSuites[i].Grease {
				t.Errorf("%s: cipher suite %d is %v, tlshacks reads %v", c.name, i, suite, theirs.CipherSuites[i])
			}
			if suite.Grease {
				greaseCount += 1
			}
		}
		if !reflect.DeepEqual(ours.CompressionMethods, theirs.CompressionMethods) {
			t.Errorf("%s: compression methods differ", c.name)
		}
		if len(ours.Extensions) != len(theirs.Extensions) {
			t.Fatalf("%s: %d extensions, tlshacks reads %d", c.name, len(ours.Extensions), len(theirs.Extensions))
		}
		for i, extension := range ours.Extensions {
			other := theirs.Extensions[i]
			if extension.Type != other.Type || extension.Grease != other.Grease || !reflect.DeepEqual(extension.Data, other.Data) {
				t.Errorf("%s: extension %d (type %d) differs from tlshacks' read", c.name, i, extension.Type)
			}
			if extension.Grease {
				greaseCount += 1
			}
		}
		if ours.Info.ServerName == nil || theirs.Info.ServerName == nil || *ours.Info.ServerName != *theirs.Info.ServerName || *ours.Info.ServerName != testTlsHelloServerName {
			t.Errorf("%s: server name differs", c.name)
		}
		if !reflect.DeepEqual(ours.Info.Protocols, theirs.Info.Protocols) || ours.Info.SCTs != theirs.Info.SCTs {
			t.Errorf("%s: protocols or SCT request differ", c.name)
		}
		if ja3 := tlshacks.JA3String(ours); ja3 != theirs.Info.JA3String {
			t.Errorf("%s: JA3 %q, tlshacks reads %q", c.name, ja3, theirs.Info.JA3String)
		}
		if c.name == "chrome" && greaseCount == 0 {
			t.Errorf("the chrome hello has no GREASE value to compare")
		}
		if meta.ServerNameValueEnd <= meta.ServerNameValueStart {
			t.Errorf("%s: the server name span %d..%d is empty", c.name, meta.ServerNameValueStart, meta.ServerNameValueEnd)
		}
	}
}

// The GREASE rule marks exactly the codes tlshacks' IANA tables mark, for
// every cipher suite and extension code.
func TestTlsGreaseValueMatchesTlshacksTables(t *testing.T) {
	for code := range 1 << 16 {
		grease := tlsGreaseValue(uint16(code))
		if suiteGrease := tlshacks.CipherSuites[uint16(code)].Grease; grease != suiteGrease {
			t.Errorf("cipher suite 0x%04x grease %t, the table says %t", code, grease, suiteGrease)
		}
		if extensionGrease := tlshacks.Extensions[uint16(code)].Grease; grease != extensionGrease {
			t.Errorf("extension 0x%04x grease %t, the table says %t", code, grease, extensionGrease)
		}
	}
}
