package health

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestHealthExtraBranches(t *testing.T) {
	c := New()
	c.Add(Probe{})
	c.Add(Probe{Name: "x"})
	if len(c.probes) != 0 {
		t.Fatalf("invalid probes added: %+v", c.probes)
	}
	c.Add(Probe{Name: "fail", Check: func(context.Context) error { return errors.New("fail") }})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.WaitReady(ctx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitReady(canceled) = %v", err)
	}
}
