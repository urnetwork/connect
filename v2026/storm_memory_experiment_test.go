package connect

// The memory of a connect storm, measured (owner 2026-12-15: "if we budget
// connect storm memory usage, we can probably still use a 32/32 profile").
// Opt-in: URNETWORK_STORM_MEMORY_EXPERIMENT=1. It sizes the dial ledger
// (transport_dial_memory.go) and is not a gate.
//
// The servers run in a child process, so the client's allocation counters
// (/gc/heap/allocs:bytes) count the client alone: a TLS 1.3 server with an
// ECDSA certificate and an ECH key, serving a websocket upgrade (the H1
// carrier's dial), and a QUIC listener (the H3 carrier's). The client takes
// Go's default key share, the hybrid X25519MLKEM768, as a PQ-on client does.
// A platform-auth check verifies a real ML-DSA-87 certificate and proof.

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	quic "github.com/urnetwork/quic-go/v2026"

	"github.com/urnetwork/connect/v2026/protocol"
)

const (
	stormMemoryHost       = "storm.platform.example"
	stormMemoryPublicName = "ech-public.platform.example"
	stormMemoryAlpn       = "storm"
)

// An ECH config list of one X25519/HKDF-SHA256/AES-128-GCM config
// (draft-ietf-tls-esni), its config, and its private key.
func stormMemoryEchConfig(t *testing.T, configId uint8) (configList []byte, config []byte, privateKey []byte) {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	append16 := func(b []byte, value []byte) []byte {
		b = append(b, byte(len(value)>>8), byte(len(value)))
		return append(b, value...)
	}
	contents := []byte{configId, 0x00, 0x20}
	contents = append16(contents, key.PublicKey().Bytes())
	contents = append16(contents, []byte{0x00, 0x01, 0x00, 0x01})
	contents = append(contents, 0)
	contents = append(contents, byte(len(stormMemoryPublicName)))
	contents = append(contents, stormMemoryPublicName...)
	contents = append16(contents, nil)
	config = append16([]byte{0xfe, 0x0d}, contents)
	return append16(nil, config), config, key.Bytes()
}

func stormMemoryWriteFile(t *testing.T, dir string, name string, value []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), value, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stormMemoryReadFile(t *testing.T, dir string, name string) []byte {
	t.Helper()
	value, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// The server half, run in the child process the experiment starts.
func TestStormMemoryExperimentServer(t *testing.T) {
	dir := os.Getenv("URNETWORK_STORM_MEMORY_SERVER_DIR")
	if dir == "" {
		t.Skip("the server half of TestStormMemoryExperiment")
	}
	certificate, err := tls.X509KeyPair(
		stormMemoryReadFile(t, dir, "cert.pem"),
		stormMemoryReadFile(t, dir, "key.pem"),
	)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"http/1.1", stormMemoryAlpn},
		EncryptedClientHelloKeys: []tls.EncryptedClientHelloKey{{
			Config:      stormMemoryReadFile(t, dir, "ech.config"),
			PrivateKey:  stormMemoryReadFile(t, dir, "ech.key"),
			SendAsRetry: true,
		}},
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				if _, _, err := ws.ReadMessage(); err != nil {
					return
				}
			}
		}),
		TLSConfig: tlsConfig,
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.ServeTLS(listener, "", "")
	quicListener, err := quic.ListenAddr("127.0.0.1:0", tlsConfig.Clone(), &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := quicListener.Accept(context.Background())
			if err != nil {
				return
			}
			go func() {
				<-conn.Context().Done()
			}()
		}
	}()
	fmt.Printf("STORM_PORTS %s %s\n", listener.Addr().String(), quicListener.Addr().String())
	// until the parent closes stdin
	io.Copy(io.Discard, os.Stdin)
}

func stormMemoryMetric(name string) uint64 {
	samples := []metrics.Sample{{Name: name}}
	metrics.Read(samples)
	return samples[0].Value.Uint64()
}

// The client bytes one op allocates, over n ops after a warm one.
func stormMemoryAllocsPerOp(t *testing.T, n int, op func() error) float64 {
	t.Helper()
	if err := op(); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	before := stormMemoryMetric("/gc/heap/allocs:bytes")
	for i := 0; i < n; i += 1 {
		if err := op(); err != nil {
			t.Fatal(err)
		}
	}
	return float64(stormMemoryMetric("/gc/heap/allocs:bytes")-before) / float64(n)
}

func TestStormMemoryExperiment(t *testing.T) {
	if os.Getenv("URNETWORK_STORM_MEMORY_EXPERIMENT") != "1" {
		t.Skip("opt-in: URNETWORK_STORM_MEMORY_EXPERIMENT=1")
	}
	dir := t.TempDir()
	var pool *x509.CertPool
	{
		// one certificate for the platform name and the ECH public name
		privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: stormMemoryHost},
			DNSNames:              []string{stormMemoryHost, stormMemoryPublicName},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		pool = x509.NewCertPool()
		pool.AddCert(parsed)
		keyDer, err := x509.MarshalPKCS8PrivateKey(privateKey)
		if err != nil {
			t.Fatal(err)
		}
		stormMemoryWriteFile(t, dir, "cert.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		stormMemoryWriteFile(t, dir, "key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDer}))
	}
	echConfigList, echConfig, echKey := stormMemoryEchConfig(t, 7)
	stormMemoryWriteFile(t, dir, "ech.config", echConfig)
	stormMemoryWriteFile(t, dir, "ech.key", echKey)
	// a config the server has no key for: rejected, with the retry configs
	staleEchConfigList, _, _ := stormMemoryEchConfig(t, 9)

	child := exec.Command(os.Args[0], "-test.run=^TestStormMemoryExperimentServer$", "-test.v")
	child.Env = append(os.Environ(), "URNETWORK_STORM_MEMORY_SERVER_DIR="+dir, "URNETWORK_STORM_MEMORY_EXPERIMENT=")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		child.Wait()
	})
	var tlsAddr, quicAddr string
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if fields := strings.Fields(scanner.Text()); len(fields) == 3 && fields[0] == "STORM_PORTS" {
			tlsAddr, quicAddr = fields[1], fields[2]
			break
		}
	}
	if tlsAddr == "" {
		t.Fatal("the server child gave no ports")
	}
	go io.Copy(io.Discard, stdout)

	clientConfig := func(echList []byte) *tls.Config {
		return &tls.Config{
			ServerName:                     stormMemoryHost,
			RootCAs:                        pool,
			NextProtos:                     []string{"http/1.1"},
			EncryptedClientHelloConfigList: echList,
		}
	}
	tlsHandshake := func(config *tls.Config) (*tls.Conn, error) {
		conn, err := tls.Dial("tcp", tlsAddr, config)
		if err != nil {
			return nil, err
		}
		if conn.ConnectionState().CurveID != tls.X25519MLKEM768 {
			conn.Close()
			return nil, fmt.Errorf("key exchange %s, want X25519MLKEM768", conn.ConnectionState().CurveID)
		}
		return conn, nil
	}
	const n = 50
	results := []string{}
	note := func(name string, bytesPerOp float64) {
		results = append(results, fmt.Sprintf("%-44s %9.0f B/op (%6.1f KiB)", name, bytesPerOp, bytesPerOp/1024))
	}

	note("tls 1.3 handshake, X25519MLKEM768", stormMemoryAllocsPerOp(t, n, func() error {
		conn, err := tlsHandshake(clientConfig(nil))
		if err != nil {
			return err
		}
		return conn.Close()
	}))
	note("tls 1.3 handshake, X25519 only", stormMemoryAllocsPerOp(t, n, func() error {
		config := clientConfig(nil)
		config.CurvePreferences = []tls.CurveID{tls.X25519}
		conn, err := tls.Dial("tcp", tlsAddr, config)
		if err != nil {
			return err
		}
		return conn.Close()
	}))
	note("tls 1.3 + ECH accepted, X25519MLKEM768", stormMemoryAllocsPerOp(t, n, func() error {
		conn, err := tlsHandshake(clientConfig(echConfigList))
		if err != nil {
			return err
		}
		if !conn.ConnectionState().ECHAccepted {
			conn.Close()
			return errors.New("ECH was not accepted")
		}
		return conn.Close()
	}))
	note("tls 1.3 + ECH rejected, then retried", stormMemoryAllocsPerOp(t, n, func() error {
		_, err := tlsHandshake(clientConfig(staleEchConfigList))
		var rejection *tls.ECHRejectionError
		if !errors.As(err, &rejection) {
			return fmt.Errorf("a stale ECH config was not rejected: %v", err)
		}
		conn, err := tlsHandshake(clientConfig(rejection.RetryConfigList))
		if err != nil {
			return err
		}
		return conn.Close()
	}))
	wsDialer := func() *websocket.Dialer {
		return &websocket.Dialer{
			NetDialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, tlsAddr)
			},
			TLSClientConfig:  clientConfig(nil),
			ReadBufferSize:   4 * 1024,
			WriteBufferSize:  4 * 1024,
			HandshakeTimeout: 10 * time.Second,
		}
	}
	wsUrl := "wss://" + stormMemoryHost + "/ws"
	note("websocket over tls (h1 carrier dial)", stormMemoryAllocsPerOp(t, n, func() error {
		ws, _, err := wsDialer().DialContext(context.Background(), wsUrl, nil)
		if err != nil {
			return err
		}
		return ws.Close()
	}))
	note("quic handshake (h3 carrier dial)", stormMemoryAllocsPerOp(t, n, func() error {
		config := clientConfig(nil)
		config.NextProtos = []string{stormMemoryAlpn}
		conn, err := quic.DialAddr(context.Background(), quicAddr, config, &quic.Config{})
		if err != nil {
			return err
		}
		return conn.CloseWithError(0, "")
	}))

	root := platformAuthTestKey(t, 0x11)
	front := newPlatformAuthTestFront(t, root, platformAuthTestNow.Add(-time.Hour), platformAuthTestNow.Add(time.Hour))
	exporter := make([]byte, 32)
	encodedProof := front.encodedProof(t, protocol.PlatformServiceConnect, exporter)
	note("platform auth, certificate + proof (ML-DSA-87)", stormMemoryAllocsPerOp(t, n, func() error {
		policy := newPlatformAuthTestPolicy(t, root, nil)
		if err := policy.checkEncodedProof(platformAuthTestConnectHost, protocol.PlatformServiceConnect, exporter, encodedProof); err != nil {
			return err
		}
		if platformAuthTestOutcomes(policy)[PlatformAuthOutcomeVerified] != 1 {
			return fmt.Errorf("the proof was not verified: %v", platformAuthTestOutcomes(policy))
		}
		return nil
	}))
	heldPolicy := newPlatformAuthTestPolicy(t, root, nil)
	note("platform auth, proof of a held certificate", stormMemoryAllocsPerOp(t, n, func() error {
		return heldPolicy.checkEncodedProof(platformAuthTestConnectHost, protocol.PlatformServiceConnect, exporter, encodedProof)
	}))

	// a burst of parallel h1 dials, as a kick of every window's carrier
	for _, burst := range []int{12, 20} {
		runtime.GC()
		baseline := stormMemoryMetric("/memory/classes/heap/objects:bytes")
		var peak atomic.Uint64
		stop := make(chan struct{})
		sampled := make(chan struct{})
		go func() {
			defer close(sampled)
			for {
				select {
				case <-stop:
					return
				default:
				}
				if value := stormMemoryMetric("/memory/classes/heap/objects:bytes"); peak.Load() < value {
					peak.Store(value)
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()
		conns := make([]*websocket.Conn, burst)
		var wait sync.WaitGroup
		var failures atomic.Int64
		for i := 0; i < burst; i += 1 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				ws, _, err := wsDialer().DialContext(context.Background(), wsUrl, nil)
				if err != nil {
					failures.Add(1)
					return
				}
				conns[i] = ws
			}()
		}
		wait.Wait()
		close(stop)
		<-sampled
		runtime.GC()
		retained := stormMemoryMetric("/memory/classes/heap/objects:bytes")
		for _, ws := range conns {
			if ws != nil {
				ws.Close()
			}
		}
		results = append(results, fmt.Sprintf(
			"burst of %2d parallel h1 dials: peak +%.0f KiB over baseline (%.1f KiB/dial), %.1f KiB/conn retained after gc, %d failed",
			burst,
			float64(peak.Load()-baseline)/1024,
			float64(peak.Load()-baseline)/1024/float64(burst),
			float64(retained-baseline)/1024/float64(burst),
			failures.Load(),
		))
	}

	for _, result := range results {
		t.Log(result)
	}
}
