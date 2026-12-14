package mqtt

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/crs2007/callmqtt/internal/config"
)

type probeObservation struct {
	connect *packets.Connect
	packets []byte
	err     error
}

func probeBroker(t *testing.T, tlsCfg *tls.Config, reason *byte, onConnect func()) (*config.Config, <-chan probeObservation) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg := testConfig(t)
	cfg.MQTT.Host = "127.0.0.1"
	cfg.MQTT.Port = listener.Addr().(*net.TCPAddr).Port
	cfg.MQTT.Username = "probe-user"
	cfg.MQTT.Password = "probe-secret"
	result := make(chan probeObservation, 1)
	go func() {
		observation := probeObservation{}
		defer func() { result <- observation }()
		conn, err := listener.Accept()
		if err != nil {
			observation.err = err
			return
		}
		defer conn.Close()
		if tlsCfg != nil {
			conn = tls.Server(conn, tlsCfg)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		packet, err := packets.ReadPacket(conn)
		if err != nil {
			observation.err = err
			return
		}
		var ok bool
		observation.connect, ok = packet.Content.(*packets.Connect)
		if !ok {
			observation.err = errors.New("first packet was not CONNECT")
			return
		}
		if onConnect != nil {
			onConnect()
		}
		if reason != nil {
			_, err = (&packets.Connack{ReasonCode: *reason, Properties: &packets.Properties{
				ReasonString: "untrusted broker detail probe-secret",
			}}).WriteTo(conn)
			if err != nil {
				observation.err = err
				return
			}
		}
		for {
			packet, err = packets.ReadPacket(conn)
			if err != nil {
				if !errors.Is(err, io.EOF) {
					observation.err = err
				}
				return
			}
			observation.packets = append(observation.packets, packet.Type)
		}
	}()
	return cfg, result
}

func checkProbe(t *testing.T, cfg *config.Config, result <-chan probeObservation, disconnect bool) string {
	t.Helper()
	var observation probeObservation
	select {
	case observation = <-result:
	case <-time.After(6 * time.Second):
		t.Fatal("probe did not close its transport")
	}
	if observation.err != nil {
		t.Fatalf("broker: %v", observation.err)
	}
	connect := observation.connect
	if connect == nil {
		t.Fatal("no CONNECT received")
	}
	if connect.ProtocolVersion != 5 || !connect.CleanStart || connect.Properties == nil ||
		connect.Properties.SessionExpiryInterval == nil || *connect.Properties.SessionExpiryInterval != 0 {
		t.Error("probe must use MQTT v5, clean start and zero session expiry")
	}
	if connect.WillFlag || connect.WillTopic != "" || len(connect.WillMessage) != 0 {
		t.Error("probe configured a Will")
	}
	if !connect.UsernameFlag || connect.Username != cfg.MQTT.Username ||
		!connect.PasswordFlag || string(connect.Password) != cfg.MQTT.Password {
		t.Error("probe did not honour credentials")
	}
	if connect.ClientID == "" || connect.ClientID == cfg.MQTT.ClientID {
		t.Error("probe must not use the configured client ID")
	}
	if disconnect {
		if len(observation.packets) != 1 || observation.packets[0] != packets.DISCONNECT {
			t.Errorf("packets after CONNECT = %v, want only DISCONNECT", observation.packets)
		}
	} else if len(observation.packets) != 0 {
		t.Errorf("packets after CONNECT = %v, want none", observation.packets)
	}
	return connect.ClientID
}

func TestTestConnectionSuccessAndUniqueIDs(t *testing.T) {
	var previousID string
	for attempt := 0; attempt < 2; attempt++ {
		reason := byte(0)
		cfg, result := probeBroker(t, nil, &reason, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := TestConnection(ctx, cfg)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		clientID := checkProbe(t, cfg, result, true)
		if clientID == previousID {
			t.Error("separate probes reused a client ID")
		}
		previousID = clientID
	}
}

func TestTestConnectionRejection(t *testing.T) {
	for _, reason := range []byte{0x86, 0x87, 0x88} {
		t.Run(fmt.Sprintf("0x%02X", reason), func(t *testing.T) {
			cfg, result := probeBroker(t, nil, &reason, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := TestConnection(ctx, cfg)
			if err == nil || !strings.Contains(err.Error(), "CONNACK") || strings.Contains(err.Error(), cfg.MQTT.Password) {
				t.Fatalf("expected actionable, secret-free rejection; got %v", err)
			}
			if reason == 0x86 || reason == 0x87 {
				if !strings.Contains(err.Error(), "authentication") {
					t.Errorf("missing authentication guidance: %v", err)
				}
			}
			checkProbe(t, cfg, result, false)
		})
	}
}

func TestTestConnectionTimeoutAndCancel(t *testing.T) {
	for _, cancelOnConnect := range []bool{false, true} {
		name := "timeout"
		if cancelOnConnect {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			var ctx context.Context
			var cancel context.CancelFunc
			if cancelOnConnect {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 250*time.Millisecond)
			}
			defer cancel()
			var onConnect func()
			want := context.DeadlineExceeded
			if cancelOnConnect {
				onConnect = cancel
				want = context.Canceled
			}
			cfg, result := probeBroker(t, nil, nil, onConnect)
			if err := TestConnection(ctx, cfg); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			checkProbe(t, cfg, result, false)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := TestConnection(ctx, testConfig(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("already-canceled context: %v", err)
	}
}

func TestTestConnectionTLS(t *testing.T) {
	certPEM, keyPEM := generateSelfSignedCert(t)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	reason := byte(0)
	cfg, result := probeBroker(t, &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12,
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: mustPool(t, certPEM),
	}, &reason, nil)
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.MQTT.TLS = config.TLS{Enabled: true, CAFile: certPath, CertFile: certPath, KeyFile: keyPath}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := TestConnection(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	checkProbe(t, cfg, result, true)
}

func TestTestConnectionInvalidCA(t *testing.T) {
	for _, exists := range []bool{false, true} {
		cfg := testConfig(t)
		caPath := filepath.Join(t.TempDir(), "ca.pem")
		if exists {
			if err := os.WriteFile(caPath, []byte("not a certificate"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		cfg.MQTT.TLS = config.TLS{Enabled: true, CAFile: caPath}
		if err := TestConnection(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "mqtt.tls.ca_file") {
			t.Fatalf("expected CA configuration error, got %v", err)
		}
	}
}
