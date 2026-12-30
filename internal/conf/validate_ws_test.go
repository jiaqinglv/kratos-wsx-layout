package conf

import "testing"

func TestValidateWS(t *testing.T) {
	b := validBootstrap()
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(ws disabled) error = %v", err)
	}
	b.Ws = &WS{Enabled: false}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(ws disabled explicit) error = %v", err)
	}

	valid := []*WS{
		{Enabled: true},
		{
			Enabled:          true,
			Path:             "/ws",
			Addr:             "127.0.0.1:0",
			ProtocolVersion:  "auto",
			MaxConnections:   100,
			MaxMessageSize:   1024,
			IdleTimeout:      -1,
			SendQueueSize:    16,
			WriteTimeoutSeconds: 5,
			AuthTimeoutSeconds:  5,
		},
	}
	for _, wsCfg := range valid {
		b.Ws = wsCfg
		if err := Validate(b); err != nil {
			t.Fatalf("Validate(%+v) error = %v", wsCfg, err)
		}
	}

	cases := []*WS{
		{Enabled: true, Path: "ws"},
		{Enabled: true, Addr: "127.0.0.1"},
		{Enabled: true, ProtocolVersion: "v3"},
		{Enabled: true, MaxConnections: -1},
		{Enabled: true, MaxMessageSize: -1},
		{Enabled: true, IdleTimeout: -2},
		{Enabled: true, HeartbeatSleepTime: -1},
		{Enabled: true, HeartbeatTimeSeconds: -1},
		{Enabled: true, SendQueueSize: -1},
		{Enabled: true, WriteTimeoutSeconds: -1},
		{Enabled: true, AuthTimeoutSeconds: -1},
	}
	for _, wsCfg := range cases {
		b.Ws = wsCfg
		if err := Validate(b); err == nil {
			t.Fatalf("Validate(%+v) error = nil, want error", wsCfg)
		}
	}
}
