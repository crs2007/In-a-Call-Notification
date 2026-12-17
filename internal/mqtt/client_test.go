package mqtt

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/crs2007/callmqtt/internal/config"
)

// TestPublishTimeoutConstant pins the 5s bound from TODO 5.3: the engine's
// poll loop can never stall more than one tick-plus-publishTimeout on a
// half-open socket. If this drifts, docs/mqtt.md and the reasoning in
// client.go's comments drift with it, so change it deliberately.
func TestPublishTimeoutConstant(t *testing.T) {
	if publishTimeout != 5*time.Second {
		t.Errorf("publishTimeout = %s, want 5s", publishTimeout)
	}
}

// TestBoundedPublishContextBoundsAnUnboundedCtx is the regression test for
// TODO 5.3: a ctx that would otherwise block forever (context.Background(),
// against a broker that never acks) must come back with a deadline instead
// of none. There's no fake broker in this package to actually hang a publish
// against, so this asserts the thing that makes hanging impossible in the
// first place: publish() never uses the caller's ctx unbounded, it always
// derives a child ctx with a deadline no later than now+publishTimeout.
func TestBoundedPublishContextBoundsAnUnboundedCtx(t *testing.T) {
	before := time.Now()

	ctx, cancel := boundedPublishContext(context.Background())
	defer cancel()

	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("boundedPublishContext(context.Background()) has no deadline; a stuck PUBACK would hang forever")
	}

	after := time.Now()

	if deadline.Before(before.Add(publishTimeout)) {
		t.Errorf("deadline %s is more than publishTimeout early relative to call start %s", deadline, before)
	}
	if deadline.After(after.Add(publishTimeout)) {
		t.Errorf("deadline %s is later than publishTimeout after call end %s; caller ctx was not bounded", deadline, after)
	}
}

// TestBoundedPublishContextNeverLoosensACallersDeadline confirms the bound is
// additive, not a replacement: a caller that already passed a tighter
// deadline (e.g. a request-scoped ctx) must keep it. publishTimeout should
// only ever shorten an absent or overly generous deadline, never lengthen one
// the caller already set.
func TestBoundedPublishContextNeverLoosensACallersDeadline(t *testing.T) {
	tight := 50 * time.Millisecond
	parent, parentCancel := context.WithTimeout(context.Background(), tight)
	defer parentCancel()

	before := time.Now()
	ctx, cancel := boundedPublishContext(parent)
	defer cancel()

	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("boundedPublishContext lost the parent's deadline entirely")
	}
	if deadline.After(before.Add(tight + 10*time.Millisecond)) {
		t.Errorf("deadline %s did not respect the caller's tighter %s deadline", deadline, tight)
	}

	select {
	case <-ctx.Done():
		// Expected: the caller's own tight deadline fired.
	case <-time.After(publishTimeout):
		t.Error("ctx did not expire on the caller's tighter deadline within publishTimeout")
	}
}

// --- 7.1: republish (onConnectionUp's detached body) ------------------------

// fakeConnectionPublisher is a connectionPublisher that records every publish
// instead of talking to a broker — there is no fake broker in this package,
// and *autopaho.ConnectionManager can't be built without dialing one, so this
// is what makes republish (and therefore onConnectionUp's actual logic)
// testable at all.
type fakeConnectionPublisher struct {
	mu sync.Mutex

	published  []*paho.Publish
	calls      int
	failFirstN int    // the first N calls fail, to simulate one publish in the chain erroring
	failTopic  string // every publish to this topic fails, to simulate one specific step erroring
}

func (f *fakeConnectionPublisher) Publish(_ context.Context, p *paho.Publish) (*paho.PublishResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.calls <= f.failFirstN || (f.failTopic != "" && p.Topic == f.failTopic) {
		return nil, errors.New("fake broker: publish failed")
	}
	f.published = append(f.published, p)
	return &paho.PublishResponse{}, nil
}

// newTestClient builds a Client that never dials a broker: its cfg comes from
// the same testConfig used in discovery_test.go, and cm/stateSource are left
// for the test to set up.
func newTestClient(t *testing.T) *Client {
	t.Helper()
	return &Client{cfg: testConfig(t), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// TestRepublishPublishesDiscoveryStateThenOnline is the 7.1 repro plus the
// issue #5 ordering: on a (re)connect, republish (onConnectionUp's actual
// body) must publish, in order, the discovery config, then — because a state
// source is wired — the payload SetStateSource's func returned, verbatim and
// with the same retain setting PublishState itself would use, and only then
// retained "online". Availability last is the point: Home Assistant keeps an
// entity's last state across "offline", so "online" ahead of the state would
// briefly re-expose a stale "on".
func TestRepublishPublishesDiscoveryStateThenOnline(t *testing.T) {
	c := newTestClient(t)
	want := Payload{
		Device:     "sharon-pc",
		State:      "active",
		App:        "teams",
		Apps:       []string{"teams"},
		Confidence: 0.9,
		Network:    "Home",
		Timestamp:  time.Date(2026, 9, 18, 10, 0, 0, 0, time.UTC),
	}
	c.SetStateSource(func() (Payload, bool) { return want, true })

	fake := &fakeConnectionPublisher{}
	c.republish(context.Background(), fake)

	if len(fake.published) != 5 {
		t.Fatalf("published %d messages, want 5 (three discoveries, state, online)", len(fake.published))
	}

	disc := fake.published[0]
	if disc.Topic != DiscoveryTopic(c.cfg) {
		t.Errorf("discovery publish topic = %q, want %q", disc.Topic, DiscoveryTopic(c.cfg))
	}

	if fake.published[1].Topic != StatusDiscoveryTopic(c.cfg) || !fake.published[1].Retain {
		t.Fatal("missing retained status discovery")
	}
	state := fake.published[3]
	if state.Topic != c.cfg.Topics.State {
		t.Errorf("state publish topic = %q, want %q", state.Topic, c.cfg.Topics.State)
	}

	avail := fake.published[4]
	if avail.Topic != c.cfg.Topics.Availability || string(avail.Payload) != Online || !avail.Retain {
		t.Errorf("availability publish = %+v, want retained %q on %s, and it must come last", avail, Online, c.cfg.Topics.Availability)
	}
	if state.Retain != c.cfg.MQTT.Retain {
		t.Errorf("republished state retain = %v, want %v (must match mqtt.retain)", state.Retain, c.cfg.MQTT.Retain)
	}
	var got Payload
	if err := json.Unmarshal(state.Payload, &got); err != nil {
		t.Fatalf("unmarshal republished state: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("republished payload = %+v, want %+v", got, want)
	}
}

// TestRepublishSkipsStateWhenSourceReportsNotOK covers the ok == false half
// of SetStateSource's contract: nothing has been evaluated yet (e.g. a
// connect that races the engine's first poll), so republish must not invent
// a zero-value Payload to send.
func TestRepublishSkipsStateWhenSourceReportsNotOK(t *testing.T) {
	c := newTestClient(t)
	c.SetStateSource(func() (Payload, bool) { return Payload{}, false })

	fake := &fakeConnectionPublisher{}
	c.republish(context.Background(), fake)

	for _, p := range fake.published {
		if p.Topic == c.cfg.Topics.State {
			t.Errorf("state was published even though the state source reported ok=false: %+v", p)
		}
	}
	if len(fake.published) != 4 {
		t.Errorf("published %d messages, want 4 (three discoveries, online only)", len(fake.published))
	}
}

// TestRepublishSkipsStateWhenNoSourceIsWired covers a Client that never had
// SetStateSource called on it at all — the state it would have gained from
// 7.1 must be a no-op, not a nil-pointer panic.
func TestRepublishSkipsStateWhenNoSourceIsWired(t *testing.T) {
	c := newTestClient(t)

	fake := &fakeConnectionPublisher{}
	c.republish(context.Background(), fake)

	if len(fake.published) != 4 {
		t.Errorf("published %d messages, want 4 (three discoveries, online only, no state source wired)", len(fake.published))
	}
}

// TestRepublishContinuesAfterDiscoveryFailure pins the independence contract
// in republish's doc comment: a failure on one publish must not skip the
// rest, since state and availability each still help Home Assistant catch up
// as much as they can from a broker that just forgot everything.
func TestRepublishContinuesAfterDiscoveryFailure(t *testing.T) {
	c := newTestClient(t)
	c.SetStateSource(func() (Payload, bool) { return Payload{State: "active"}, true })

	fake := &fakeConnectionPublisher{failFirstN: 1} // the discovery publish, now first, fails
	c.republish(context.Background(), fake)

	var sawState, sawOnline bool
	for _, p := range fake.published {
		switch p.Topic {
		case c.cfg.Topics.State:
			sawState = true
		case c.cfg.Topics.Availability:
			sawOnline = true
		}
	}
	if !sawState || !sawOnline {
		t.Errorf("a failed discovery publish must not skip state or availability: state=%v online=%v", sawState, sawOnline)
	}
}

// TestRepublishStillGoesOnlineAfterStateFailure covers the one step that
// sits between the others: with state published before "online" (issue #5),
// a failed state publish must not take availability down with it, or a
// flaky first publish after a reconnect would leave the entity `unavailable`
// until the next heartbeat despite a perfectly live connection.
func TestRepublishStillGoesOnlineAfterStateFailure(t *testing.T) {
	c := newTestClient(t)
	c.SetStateSource(func() (Payload, bool) { return Payload{State: "active"}, true })

	fake := &fakeConnectionPublisher{failTopic: c.cfg.Topics.State}
	c.republish(context.Background(), fake)

	if len(fake.published) != 4 {
		t.Fatalf("published %d messages, want 4 (three discoveries, online; state failed)", len(fake.published))
	}
	last := fake.published[len(fake.published)-1]
	if last.Topic != c.cfg.Topics.Availability || string(last.Payload) != Online {
		t.Errorf("last publish = %+v, want %q on %s even though the state publish failed", last, Online, c.cfg.Topics.Availability)
	}
}

// --- 7.5: buildTLSConfig -----------------------------------------------------

// generateSelfSignedCert returns a throwaway self-signed certificate and its
// PEM-encoded key, freshly minted for the calling test. There is no
// checked-in fixture PEM in this repo to reuse, and generating one keeps a
// test from ever depending on a certificate's expiry date.
func generateSelfSignedCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "callmqtt-test"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestBuildTLSConfigDisabledReturnsNil(t *testing.T) {
	got, err := buildTLSConfig(config.TLS{CAFile: "unused.pem"})
	if err != nil {
		t.Fatalf("buildTLSConfig: %v", err)
	}
	if got != nil {
		t.Errorf("buildTLSConfig with tls.enabled=false = %+v, want nil", got)
	}
}

func TestBuildTLSConfigLoadsCAFile(t *testing.T) {
	certPEM, _ := generateSelfSignedCert(t)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, certPEM, 0o600); err != nil {
		t.Fatalf("write ca file: %v", err)
	}

	got, err := buildTLSConfig(config.TLS{Enabled: true, CAFile: caPath})
	if err != nil {
		t.Fatalf("buildTLSConfig: %v", err)
	}
	if got.RootCAs == nil {
		t.Fatal("RootCAs was not populated from ca_file")
	}
	if !got.RootCAs.Equal(mustPool(t, certPEM)) {
		t.Error("RootCAs does not contain the certificate from ca_file")
	}
	if got.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want TLS 1.2", got.MinVersion)
	}
}

func mustPool(t *testing.T, pemBytes []byte) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatal("test setup: could not build a comparison cert pool")
	}
	return pool
}

func TestBuildTLSConfigRejectsMissingCAFile(t *testing.T) {
	_, err := buildTLSConfig(config.TLS{Enabled: true, CAFile: filepath.Join(t.TempDir(), "missing.pem")})
	if err == nil {
		t.Fatal("expected an error for a ca_file that does not exist")
	}
}

func TestBuildTLSConfigRejectsGarbageCAFile(t *testing.T) {
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, []byte("this is not a pem file"), 0o600); err != nil {
		t.Fatalf("write ca file: %v", err)
	}

	_, err := buildTLSConfig(config.TLS{Enabled: true, CAFile: caPath})
	if err == nil {
		t.Fatal("expected an error for a ca_file with no usable certificates")
	}
}

func TestBuildTLSConfigLoadsClientKeypair(t *testing.T) {
	certPEM, keyPEM := generateSelfSignedCert(t)
	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.pem")
	keyPath := filepath.Join(dir, "client-key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert file: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	got, err := buildTLSConfig(config.TLS{Enabled: true, CertFile: certPath, KeyFile: keyPath})
	if err != nil {
		t.Fatalf("buildTLSConfig: %v", err)
	}
	if len(got.Certificates) != 1 {
		t.Fatalf("Certificates = %d entries, want 1", len(got.Certificates))
	}
}

func TestBuildTLSConfigRejectsBadClientKeypair(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "client.pem")
	keyPath := filepath.Join(dir, "client-key.pem")
	if err := os.WriteFile(certPath, []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write cert file: %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}

	_, err := buildTLSConfig(config.TLS{Enabled: true, CertFile: certPath, KeyFile: keyPath})
	if err == nil {
		t.Fatal("expected an error for an unparsable client keypair")
	}
}

// TestBuildTLSConfigOnlyCertFileSetIsIgnored documents that buildTLSConfig
// itself stays permissive about a lone cert_file/key_file — internal/config's
// Validate is what actually rejects that combination (see config_test.go), so
// this only pins that buildTLSConfig doesn't also need to duplicate the
// check to behave safely if ever called with an unvalidated config.TLS.
func TestBuildTLSConfigOnlyCertFileSetIsIgnored(t *testing.T) {
	certPEM, _ := generateSelfSignedCert(t)
	certPath := filepath.Join(t.TempDir(), "client.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatalf("write cert file: %v", err)
	}

	got, err := buildTLSConfig(config.TLS{Enabled: true, CertFile: certPath})
	if err != nil {
		t.Fatalf("buildTLSConfig: %v", err)
	}
	if len(got.Certificates) != 0 {
		t.Errorf("Certificates = %d entries, want 0 (key_file was never set)", len(got.Certificates))
	}
}

func TestBuildTLSConfigInsecureSkipVerifyPassthrough(t *testing.T) {
	got, err := buildTLSConfig(config.TLS{Enabled: true, InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("buildTLSConfig: %v", err)
	}
	if !got.InsecureSkipVerify { //nolint:gosec // asserting the pass-through, not weakening anything
		t.Error("InsecureSkipVerify was not passed through from config.TLS")
	}
}

func TestBrokerURLHandlesIPv6Literals(t *testing.T) {
	tests := []struct {
		host, want string
	}{
		{"fd00::1", "[fd00::1]:1883"},
		{"[fd00::1]", "[fd00::1]:1883"},
		{"::1", "[::1]:1883"},
		{"broker.local", "broker.local:1883"},
		{"192.168.1.10", "192.168.1.10:1883"},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			u := brokerURL("mqtt", tt.host, 1883)
			if u.Host != tt.want {
				t.Errorf("Host = %q, want %q", u.Host, tt.want)
			}
			if _, _, err := net.SplitHostPort(u.Host); err != nil {
				t.Errorf("Host %q is not dialable: %v", u.Host, err)
			}
		})
	}
}

func TestServerDisconnectWarnsOnSessionTakeover(t *testing.T) {
	var buf bytes.Buffer
	c := &Client{cfg: testConfig(t), log: slog.New(slog.NewTextHandler(&buf, nil))}

	c.onServerDisconnect(&paho.Disconnect{ReasonCode: 0x82})
	if strings.Contains(buf.String(), "client_id") {
		t.Errorf("unrelated disconnect produced a takeover warning: %s", buf.String())
	}

	c.onServerDisconnect(&paho.Disconnect{ReasonCode: reasonSessionTakenOver})
	if !strings.Contains(buf.String(), "another client is using this client_id") {
		t.Errorf("0x8E did not produce the takeover warning: %s", buf.String())
	}
}
