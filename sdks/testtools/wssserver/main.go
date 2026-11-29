// Command wssserver is a test fixture for the C#/C/C++ SDK tests: a
// WebSocket server speaking the etunnel wire protocol with scripted
// scenarios for the regression tests (#48/#49/#54).
//
// Modes:
//
//	welcome - accept, read hello, send one welcome, hold the socket open
//	drama   - welcome, req+FIN, close abruptly 300ms later (drop mid-request)
//	sink    - welcome, req+FIN, read the client's res+DATA+FIN, report bytes
//	hellocheck - parse hello strictly, verify ET_TEST_TOKEN arrives intact
//	burst   - welcome, then 24 concurrent reqs with distinct sids; reads every
//	          reply and enforces per-sid ordering (res before DATA before FIN),
//	          which concurrent ClientWebSocket.SendAsync calls used to violate.
//
// -plain serves ws:// (no TLS); tests then need no certificate dance.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

func selfSignedCert() tls.Certificate {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		log.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "etunnel-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		log.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func wsFrame(kind byte, sid uint32, payload []byte) []byte {
	f := make([]byte, 9+len(payload))
	f[0] = kind
	f[1] = byte(sid >> 24)
	f[2] = byte(sid >> 16)
	f[3] = byte(sid >> 8)
	f[4] = byte(sid)
	n := uint32(len(payload))
	f[5] = byte(n >> 24)
	f[6] = byte(n >> 16)
	f[7] = byte(n >> 8)
	f[8] = byte(n)
	copy(f[9:], payload)
	return f
}

type burstState struct {
	gotRes bool
	done   bool
}

func handle(c *websocket.Conn, mode string) {
	ctx := context.Background()
	mt, hello, err := c.Read(ctx) // hello
	if err != nil {
		return
	}
	// hello.version tests (feat: report hello.version): record the raw hello
	// JSON so a test can assert the SDK sent "version":"<V>".
	if p := os.Getenv("ETUNNEL_FIXTURE_LOG_HELLO"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintf(f, "%s\n", hello)
			f.Close()
		}
	}
	if code := os.Getenv("ETUNNEL_FIXTURE_ERROR"); code != "" {
		// The error frame etunneld sends to a client below its SDK floor. The
		// message is the contract the SDK must surface verbatim (Upgrade URL).
		var h struct {
			Version string `json:"version"`
		}
		_ = json.Unmarshal(hello, &h)
		msg := os.Getenv("ETUNNEL_FIXTURE_ERROR_MESSAGE")
		if msg == "" {
			msg = fmt.Sprintf("etunnel client %s is too old; this server runs 9.9.9 and requires SDK >= 9.0.0. Upgrade: https://etun.uk", h.Version)
		}
		b, _ := json.Marshal(map[string]string{"type": "error", "code": code, "message": msg})
		_ = c.Write(ctx, websocket.MessageText, b)
		_ = c.Close(websocket.StatusNormalClosure, code)
		return
	}
	if mode == "hellocheck" {
		var h struct {
			Type  string `json:"type"`
			Token string `json:"token"`
			Sub   string `json:"subdomain"`
		}
		if err := json.Unmarshal(hello, &h); err != nil {
			fmt.Printf("HELLO_BAD: not valid JSON: %v\n", err)
			return
		}
		if want := os.Getenv("ET_TEST_TOKEN"); h.Token != want {
			fmt.Printf("HELLO_BAD: token %q != %q\n", h.Token, want)
			return
		}
		fmt.Printf("HELLO_OK %s\n", h.Token)
		return
	}
	_ = mt
	welcome := `{"type":"welcome","url":"http://fake.t.test","hostname":"fake.t.test","subdomain":"fake","resumeToken":"tok"}`
	// -edge: the public URL the SDK will probe is the fixture's own fake
	// edge, so tests drive the probe without DNS or TLS.
	if edgeBase != "" {
		welcome = strings.Replace(welcome, "http://fake.t.test", edgeBase, 1)
	}
	// #338 batch 2: env-injectable welcome.proto for the SDK proto-gate tests
	// (missing/unset = no proto field = v1 tolerance path).
	if p := os.Getenv("ETUNNEL_FIXTURE_PROTO"); p != "" {
		welcome = fmt.Sprintf(`{"type":"welcome","proto":%s,`, p) + welcome[len(`{"type":"welcome",`):]
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(welcome)); err != nil {
		return
	}
	switch mode {
	case "drama":
		req := `{"type":"req","streamId":7,"method":"GET","path":"/slow"}`
		_ = c.Write(ctx, websocket.MessageText, []byte(req))
		_ = c.Write(ctx, websocket.MessageBinary, wsFrame(0x02, 7, nil))
		time.Sleep(300 * time.Millisecond)
		_ = c.Close(websocket.StatusAbnormalClosure, "server vanished")
	case "sink":
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"req","streamId":7,"method":"GET","path":"/big"}`))
		_ = c.Write(ctx, websocket.MessageBinary, wsFrame(0x02, 7, nil))
		var got int64
		var fin bool
		for !fin {
			m, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if m == websocket.MessageText {
				got += int64(len(data))
			} else if len(data) >= 9 && data[0] == 0x02 {
				fin = true
			} else {
				got += int64(len(data) - 9)
			}
		}
		fmt.Printf("RES_RECEIVED %d\n", got)
		_ = c.Close(websocket.StatusNormalClosure, "done")
	case "burst":
		const n = 24
		for i := 1; i <= n; i++ {
			req := fmt.Sprintf(`{"type":"req","streamId":%d,"method":"GET","path":"/p%d"}`, i, i)
			if err := c.Write(ctx, websocket.MessageText, []byte(req)); err != nil {
				return
			}
			_ = c.Write(ctx, websocket.MessageBinary, wsFrame(0x02, uint32(i), nil))
		}
		states := make(map[uint32]*burstState, n)
		for i := 1; i <= n; i++ {
			states[uint32(i)] = &burstState{}
		}
		for done := 0; done < n; {
			m, data, err := c.Read(ctx)
			if err != nil {
				fmt.Printf("BURST_BAD: read: %v\n", err)
				return
			}
			if m == websocket.MessageText {
				var r struct {
					StreamID uint32 `json:"streamId"`
				}
				if err := json.Unmarshal(data, &r); err != nil {
					fmt.Printf("BURST_BAD: res not JSON: %v\n", err)
					return
				}
				st, ok := states[r.StreamID]
				if !ok {
					fmt.Printf("BURST_BAD: res for unknown sid %d\n", r.StreamID)
					return
				}
				if st.gotRes || st.done {
					fmt.Printf("BURST_BAD: second res for sid %d\n", r.StreamID)
					return
				}
				st.gotRes = true
				continue
			}
			if len(data) < 9 {
				fmt.Printf("BURST_BAD: short binary frame\n")
				return
			}
			sid := uint32(data[1])<<24 | uint32(data[2])<<16 | uint32(data[3])<<8 | uint32(data[4])
			st, ok := states[sid]
			if !ok {
				fmt.Printf("BURST_BAD: frame for unknown sid %d\n", sid)
				return
			}
			if !st.gotRes {
				// DATA/FIN before the res header: two streams' sends interleaved
				fmt.Printf("BURST_BAD: frame for sid %d before its res\n", sid)
				return
			}
			if data[0] == 0x02 {
				st.done = true
				done++
			}
		}
		fmt.Printf("BURST_OK %d\n", n)
		_ = c.Close(websocket.StatusNormalClosure, "done")
	default: // welcome: hold the socket open until the client goes away
		// Keep reading: coder/websocket completes the Close handshake only
		// while a Read is pending, so a client's close() (and the reconnect
		// it triggers) would otherwise hang forever against this fixture.
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}
}

var edgeBase string

// edgeFixture is the fake edge for the SDK liveness-probe tests (PROTOCOL.md
// 3a). It answers /.well-known/etunnel-health from a control file so a test
// can flip the answer while the tunnel is up:
//
//	status=200|404   (default 200)
//	mark=1|0         X-Etunnel-Edge marker present? (default 1)
//	down=1           close the listener (connection refused) until removed
//
// Every hit appends a line to $ETUNNEL_FIXTURE_EDGE_HITS (if set).
func edgeFixture() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	ctrl := os.Getenv("ETUNNEL_FIXTURE_EDGE_CTRL")
	readCtrl := func(key, def string) string {
		b, err := os.ReadFile(ctrl)
		if err != nil {
			return def
		}
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), key+"="); ok {
				return v
			}
		}
		return def
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := os.Getenv("ETUNNEL_FIXTURE_EDGE_HITS"); p != "" {
			if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
				fmt.Fprintf(f, "%s %s\n", r.Method, r.URL.Path)
				f.Close()
			}
		}
		if readCtrl("mark", "1") == "1" {
			w.Header().Set("X-Etunnel-Edge", "1")
		}
		status := http.StatusOK
		if s := readCtrl("status", "200"); s == "404" {
			status = http.StatusNotFound
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("{\"ok\":true}\n"))
	})
	go func() {
		for {
			time.Sleep(100 * time.Millisecond)
			if readCtrl("down", "0") == "1" {
				_ = ln.Close()
				return
			}
		}
	}()
	go func() { _ = http.Serve(ln, h) }()
	return "http://" + ln.Addr().String()
}

func main() {
	mode := flag.String("mode", "welcome", "welcome|drama|sink|hellocheck|burst")
	addr := flag.String("listen", "127.0.0.1:0", "listen address")
	plain := flag.Bool("plain", false, "serve plain ws:// (no TLS)")
	edge := flag.Bool("edge", false, "also start the fake edge and point the welcome URL at it (stdout line 2: EDGE <url>)")
	flag.Parse()

	if *edge {
		edgeBase = edgeFixture()
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(ln.Addr().String()) // stdout protocol: tests read this line
	if edgeBase != "" {
		fmt.Println("EDGE " + edgeBase) // stdout line 2 with -edge
	}

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"etunnel-v1"}})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "done")
		c.SetReadLimit(8 << 20)
		handle(c, *mode)
	})
	if *plain {
		log.Fatal(http.Serve(ln, h))
	}
	srv := &http.Server{
		Handler:   h,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{selfSignedCert()}, NextProtos: []string{"http/1.1"}},
	}
	log.Fatal(srv.ServeTLS(ln, "", ""))
}
