package idempotency

import (
	"context"
	"testing"

	"github.com/go-kratos/kratos/v3/transport"
)

func TestDeriveKeyFingerprintCollisionResistant(t *testing.T) {
	tr := &testTransport{header: header{"Idempotency-Key": {"same"}}, method: "POST", op: "/op"}
	ctx := context.Background()

	// Old concatenation: key "x|fp=3:abc" without fingerprint collides with
	// key "x" with fingerprint "abc".
	keyWithSuffix, err := deriveKey(MiddlewareOptions{
		KeyFunc: func(context.Context, transport.Transporter, string) string {
			return "x|fp=3:abc"
		},
	}, ctx, tr, nil, "x")
	if err != nil {
		t.Fatal(err)
	}
	keyWithFingerprint, err := deriveKey(MiddlewareOptions{
		KeyFunc: func(context.Context, transport.Transporter, string) string {
			return "x"
		},
		Fingerprint: func(context.Context, any) (string, error) {
			return "abc", nil
		},
	}, ctx, tr, nil, "x")
	if err != nil {
		t.Fatal(err)
	}
	if keyWithSuffix == keyWithFingerprint {
		t.Fatalf("fingerprint key collision: both %q", keyWithSuffix)
	}

	// Default key segments are length-prefixed so ambiguous delimiters differ.
	keyA, err := deriveKey(MiddlewareOptions{}, ctx, tr, nil, "a|fp=1:b")
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := deriveKey(MiddlewareOptions{
		Fingerprint: func(context.Context, any) (string, error) { return "b", nil },
	}, ctx, tr, nil, "a")
	if err != nil {
		t.Fatal(err)
	}
	if keyA == keyB {
		t.Fatalf("default key collision: both %q", keyA)
	}
}
