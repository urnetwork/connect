package connect

// The whodis tld change (owner, 2026-12-16): clients encode with ww.dev.,
// every listener decodes both ww.dev. and the legacy ur.xyz., and every reply
// a client gets is named under a tld it decodes, an old client's included.

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// The defaults, pinned: a change to any of them changes what the deployed
// listeners and extenders must decode, so it is never silent.
func TestDnsTldDefaults(t *testing.T) {
	if WhodisDnsTld != "ww.dev." {
		t.Errorf("WhodisDnsTld = %q", WhodisDnsTld)
	}
	if LegacyDnsTld != "ur.xyz." {
		t.Errorf("LegacyDnsTld = %q", LegacyDnsTld)
	}
	// clients encode with the whodis tld first and pump to its host, and with
	// the legacy tld where that one goes unanswered, such as at a listener
	// from before it, while every listener and extender of this build decodes
	// both
	if DefaultDnsTld != WhodisDnsTld {
		t.Errorf("DefaultDnsTld = %q, expected %q", DefaultDnsTld, WhodisDnsTld)
	}
	if tlds := DefaultDnsTlds(); len(tlds) != 2 || string(tlds[0]) != WhodisDnsTld || string(tlds[1]) != LegacyDnsTld {
		t.Errorf("DefaultDnsTlds = %q", tlds)
	}
	if DefaultDnsPumpHost != WhodisDnsPumpHost {
		t.Errorf("DefaultDnsPumpHost = %q, expected %q", DefaultDnsPumpHost, WhodisDnsPumpHost)
	}
	// an extender with no record may be one from before ww.dev., which
	// decodes only the legacy tld
	if DefaultExtenderDnsTld != LegacyDnsTld {
		t.Errorf("DefaultExtenderDnsTld = %q, expected the legacy tld", DefaultExtenderDnsTld)
	}
	// the legacy tld first: a listener names a reply it has no query to pair
	// with under its first tld, and every client decodes the legacy one
	listenerTlds := DefaultDnsListenerTlds()
	if len(listenerTlds) != 2 || string(listenerTlds[0]) != LegacyDnsTld || string(listenerTlds[1]) != WhodisDnsTld {
		t.Errorf("listener tlds = %q", listenerTlds)
	}
	for name, tlds := range map[string][][]byte{
		"platform transport": DefaultPlatformTransportSettings().DnsTlds,
		"client strategy":    DefaultClientStrategySettings().DnsTlds,
	} {
		if !slices.EqualFunc(tlds, DefaultDnsTlds(), bytes.Equal) {
			t.Errorf("%s dns tlds = %q, expected %q", name, tlds, DefaultDnsTlds())
		}
	}
	if tld := DefaultExtenderActivatorSettings().DnsTld; tld != DefaultDnsTld {
		t.Errorf("an extender advertises %q, expected %q", tld, DefaultDnsTld)
	}
	responseTlds := DefaultPacketTranslationSettings().DnsResponseTlds
	for _, tld := range []string{WhodisDnsTld, LegacyDnsTld} {
		if !slices.ContainsFunc(responseTlds, func(responseTld []byte) bool { return string(responseTld) == tld }) {
			t.Errorf("a client does not decode replies under %q: %q", tld, responseTlds)
		}
	}
}

// An extender decodes the tld it advertises first, then both well-known ones,
// without repeats. One that names none advertises the client default.
func TestExtenderDnsTlds(t *testing.T) {
	cases := []struct {
		advertised string
		want       []string
	}{
		{advertised: "ww.dev.", want: []string{"ww.dev.", "ur.xyz."}},
		{advertised: "ur.xyz.", want: []string{"ur.xyz.", "ww.dev."}},
		{advertised: "carrier.example.", want: []string{"carrier.example.", "ww.dev.", "ur.xyz."}},
	}
	for _, c := range cases {
		if got := ExtenderDnsTlds(c.advertised); !slices.Equal(got, c.want) {
			t.Errorf("ExtenderDnsTlds(%q) = %q, expected %q", c.advertised, got, c.want)
		}
	}
	if got, want := ExtenderDnsTlds(""), ExtenderDnsTlds(DefaultDnsTld); !slices.Equal(got, want) {
		t.Errorf("ExtenderDnsTlds(\"\") = %q, expected %q", got, want)
	}
}

// A platform transport whose settings name no tld encodes with the default,
// as the alt whodis dialer does, instead of panicking on an empty list.
func TestPlatformTransportDnsTldFallsBackToTheDefault(t *testing.T) {
	settings := DefaultPlatformTransportSettings()
	settings.DnsTlds = nil
	transport := &PlatformTransport{settings: settings}
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != DefaultDnsTld {
		t.Errorf("tld = %q, expected %q", tld, DefaultDnsTld)
	}
	settings.DnsTlds = [][]byte{[]byte("x.example.")}
	if tld := string(transport.nextDnsTld(dnsTldPathListener).tld); tld != "x.example." {
		t.Errorf("tld = %q, expected the settings' own", tld)
	}
}

// An old client: a query from the frozen pre-2026-10 encoder, and one from the
// current encoder, under ur.xyz. both decode on a listener with the default
// tlds, as the translation and under the legacy tld. A ww.dev. query decodes
// there too, while a listener that knows only ur.xyz. (every server before
// this change) takes it for a forwarder query: the servers deploy first.
func TestDnsListenerDecodesOldAndNewClientQueries(t *testing.T) {
	listenerTlds := DefaultDnsListenerTlds()
	packet := dnsCarrierTestPacket(100, 0x21)
	header := dnsCarrierTestHeader(0x31, 1, 0)
	encodeBuf, decodeBuf := make([]byte, dnsCarrierCodecByteCount), make([]byte, dnsCarrierCodecByteCount)

	encoders := []struct {
		name   string
		tld    string
		encode func(uint16, [18]byte, []byte, []byte, []byte) (int, []byte, error)
	}{
		{name: "old client, legacy shape", tld: LegacyDnsTld, encode: legacyEncodeDnsRequest},
		{name: "old client", tld: LegacyDnsTld, encode: encodeDnsRequest},
		{name: "new client", tld: WhodisDnsTld, encode: encodeDnsRequest},
	}
	for _, encoder := range encoders {
		n, datagram, err := encoder.encode(0x4242, header, packet, encodeBuf, []byte(encoder.tld))
		if err != nil || n != len(packet) {
			t.Fatalf("%s: encode = %d, %v", encoder.name, n, err)
		}
		_, decodedHeader, out, tld, err, otherData, _, _ := decodeDnsRequest(datagram, decodeBuf, listenerTlds)
		if err != nil || otherData {
			t.Fatalf("%s: decode: err %v other %t", encoder.name, err, otherData)
		}
		if string(tld) != encoder.tld || decodedHeader != header || !bytes.Equal(out, packet) {
			t.Fatalf("%s: decoded tld %q header %x and %d bytes", encoder.name, tld, decodedHeader, len(out))
		}

		_, _, _, _, err, otherData, _, _ = decodeDnsRequest(datagram, decodeBuf, [][]byte{[]byte(LegacyDnsTld)})
		if encoder.tld == LegacyDnsTld && (err != nil || otherData) {
			t.Fatalf("%s: a legacy-only listener refused it: err %v other %t", encoder.name, err, otherData)
		}
		if encoder.tld == WhodisDnsTld && (err != nil || !otherData) {
			t.Fatalf("%s: a legacy-only listener decoded it as the translation: err %v other %t", encoder.name, err, otherData)
		}
	}
}

// The tld of every answer of one reply datagram, with its first label (the
// paired header) taken off the name.
func dnsResponseAnswerTlds(t *testing.T, datagram []byte) []string {
	t.Helper()
	var parser dnsmessage.Parser
	if _, err := parser.Start(datagram); err != nil {
		t.Fatal(err)
	}
	if err := parser.SkipAllQuestions(); err != nil {
		t.Fatal(err)
	}
	answers, err := parser.AllAnswers()
	if err != nil {
		t.Fatal(err)
	}
	tlds := []string{}
	for _, answer := range answers {
		name := answer.Header.Name.String()
		i := bytes.IndexByte([]byte(name), '.')
		if i < 0 {
			t.Fatalf("answer name %q has no tld", name)
		}
		tlds = append(tlds, name[i+1:])
	}
	return tlds
}

// A listener with the default tlds serves an old client, which encodes and
// decodes ur.xyz. alone, and a new client, which encodes with ww.dev. and
// decodes either. Each reply arrives whole: the fragment a query pairs with
// is named under that query's tld, the fragments no query pairs with under
// the tld of the client's latest query, and a reply to a client the listener
// has had no query from in the state timeout under the first tld, ur.xyz.
// Before, a fragment no query paired with went under a tld at random, and an
// old client lost every reply that drew ww.dev.
func TestDnsListenerRepliesUnderATldEachClientDecodes(t *testing.T) {
	clients := []struct {
		name         string
		port         int
		tld          string
		responseTlds [][]byte
	}{
		// a build before the change decodes replies under its own tld alone
		{name: "old client", port: 40000, tld: LegacyDnsTld, responseTlds: nil},
		{name: "new client", port: 40001, tld: WhodisDnsTld, responseTlds: DefaultDnsResponseTlds()},
	}
	for _, client := range clients {
		network := newMemoryPacketNetwork()
		serverConn := network.listen(dnsCarrierTestAddr("192.0.2.1", 4053))
		serverSettings := dnsCarrierTestSettings(nil)
		serverSettings.DnsTlds = DefaultDnsListenerTlds()
		server, err := NewPacketTranslation(t.Context(), PacketTranslationModeDecode53, serverConn, serverSettings)
		if err != nil {
			t.Fatal(err)
		}
		pumpAdded := make(chan *pumpItem, 16)
		server.pumpAddedForTest = func(item *pumpItem, limit bool) {
			pumpAdded <- item
		}

		clientConn := network.listen(dnsCarrierTestAddr("192.0.2.10", client.port))
		clientSettings := dnsCarrierTestSettings([]byte(client.tld))
		clientSettings.DnsResponseTlds = client.responseTlds
		clientTranslation, err := NewPacketTranslation(t.Context(), PacketTranslationModeDns, clientConn, clientSettings)
		if err != nil {
			t.Fatal(err)
		}

		request := dnsCarrierTestPacket(100, 0x41)
		if _, err := clientTranslation.WriteTo(request, serverConn.addr); err != nil {
			t.Fatal(err)
		}
		if received, from := readTranslatedPacket(t, client.name+" query", server); !bytes.Equal(received, request) || from != clientConn.addr.String() {
			t.Fatalf("%s: the listener read %d bytes from %s", client.name, len(received), from)
		}
		select {
		case item := <-pumpAdded:
			if string(item.tld) != client.tld {
				t.Fatalf("%s: the query was decoded under %q", client.name, item.tld)
			}
		case <-time.After(dnsCarrierTestWait):
			t.Fatalf("%s: the query queued no pump item", client.name)
		}

		respond := func(label string, wantTlds []string) {
			t.Helper()
			// three fragments: one paired with the query, two synthesized
			response := dnsCarrierTestPacket(2*(191-18+160-len(client.tld))+1, 0x52)
			c := encodeDnsResponseCount(response, []byte(client.tld))
			if c != 3 {
				t.Fatalf("%s: %d fragments", label, c)
			}
			if _, err := server.WriteTo(response, clientConn.addr); err != nil {
				t.Fatal(err)
			}
			for i := range c {
				for _, tld := range dnsResponseAnswerTlds(t, serverConn.nextWrite(t, label)) {
					if tld != wantTlds[i] {
						t.Fatalf("%s: fragment %d is named under %q, expected %q", label, i, tld, wantTlds[i])
					}
				}
			}
			if received, _ := readTranslatedPacket(t, label, clientTranslation); !bytes.Equal(received, response) {
				t.Fatalf("%s: the client read %d bytes that differ from the %d sent", label, len(received), len(response))
			}
		}
		respond(client.name+" reply", []string{client.tld, client.tld, client.tld})
		// the peer's latest query outlives its consumed pump header
		respond(client.name+" synthesized reply", []string{client.tld, client.tld, client.tld})
		// past the state timeout the listener has no query of the client's
		server.dnsPumpQueue.RemoveOlder(time.Now())
		respond(client.name+" reply with no query", []string{LegacyDnsTld, LegacyDnsTld, LegacyDnsTld})

		clientTranslation.Close()
		server.Close()
	}
}

// The latest request's tld is part of the peer snapshot a synthesized reply
// reads, beside its edns bit, and goes with it at the state timeout.
func TestPumpTldSnapshotFollowsTheLatestRequest(t *testing.T) {
	queue := newPumpQueue(DefaultPacketTranslationSettings())
	addr := dnsCarrierTestAddr("192.0.2.1", 4053)
	legacyTld, whodisTld := []byte(LegacyDnsTld), []byte(WhodisDnsTld)
	queue.Add(&pumpItem{addr: addr, tld: legacyTld})
	queue.Add(&pumpItem{addr: addr, tld: whodisTld})
	items, latest := queue.RemoveAvailable(addr, 3)
	if len(items) != 2 || string(latest.tld) != WhodisDnsTld {
		t.Fatalf("%d items under the latest tld %q", len(items), latest.tld)
	}
	// the paired items keep their own
	if string(items[0].tld) != WhodisDnsTld || string(items[1].tld) != LegacyDnsTld {
		t.Fatalf("paired items under %q and %q", items[0].tld, items[1].tld)
	}
	queue.Add(&pumpItem{addr: addr, tld: legacyTld})
	if _, latest := queue.RemoveAvailable(addr, 1); string(latest.tld) != LegacyDnsTld {
		t.Fatalf("a later request left the tld %q", latest.tld)
	}
	queue.RemoveOlder(time.Now())
	if _, latest := queue.RemoveAvailable(addr, 1); latest.tld != nil {
		t.Fatalf("an expired peer left the tld %q", latest.tld)
	}
}
