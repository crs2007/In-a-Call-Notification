package mqtt

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"math"
	"net"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/crs2007/callmqtt/internal/config"
)

// TestConnection checks broker access without publishing, subscribing, or
// disturbing the configured client's session. The caller owns network policy
// and the context deadline.
func TestConnection(ctx context.Context, cfg *config.Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg == nil {
		return fmt.Errorf("mqtt connection test requires a config")
	}
	tlsCfg, err := buildTLSConfig(cfg.MQTT.TLS)
	if err != nil {
		return fmt.Errorf("configure tls: %w", err)
	}
	var clientID string
	for clientID == "" || clientID == cfg.MQTT.ClientID {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return fmt.Errorf("generate mqtt test client ID: %w", err)
		}
		clientID = fmt.Sprintf("callmqtt-test-%x", nonce)
	}
	scheme := "mqtt"
	if tlsCfg != nil {
		scheme = "tls"
	}
	serverURL := brokerURL(scheme, cfg.MQTT.Host, cfg.MQTT.Port)
	dialer := &net.Dialer{}
	var conn net.Conn
	if tlsCfg != nil {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", serverURL.Host)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", serverURL.Host)
	}
	if err != nil {
		return fmt.Errorf("connect to mqtt broker %s (check address, port and TLS settings): %w", serverURL.Host, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	client := paho.NewClient(paho.ClientConfig{
		Conn: conn, ClientID: clientID, PacketTimeout: time.Duration(math.MaxInt64),
	})
	expiry := uint32(0)
	ack, err := client.Connect(ctx, &paho.Connect{
		ClientID: clientID, CleanStart: true,
		Username: cfg.MQTT.Username, UsernameFlag: cfg.MQTT.Username != "",
		Password: []byte(cfg.MQTT.Password), PasswordFlag: cfg.MQTT.Password != "",
		Properties: &paho.ConnectProperties{SessionExpiryInterval: &expiry},
	})
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("mqtt connection test: %w", ctx.Err())
		}
		if ack != nil && ack.ReasonCode >= 0x80 {
			if ack.ReasonCode == 0x86 || ack.ReasonCode == 0x87 {
				return fmt.Errorf("mqtt authentication rejected (CONNACK 0x%02X): check username, password and broker permissions", ack.ReasonCode)
			}
			return fmt.Errorf("mqtt broker rejected connection (CONNACK 0x%02X): check broker configuration", ack.ReasonCode)
		}
		return fmt.Errorf("mqtt handshake with %s failed: %w", serverURL.Host, err)
	}
	if err := client.Disconnect(&paho.Disconnect{ReasonCode: 0}); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("mqtt connection test: %w", ctx.Err())
		}
		return fmt.Errorf("disconnect mqtt connection test: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mqtt connection test: %w", err)
	}
	return nil
}
