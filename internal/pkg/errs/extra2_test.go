package errs

import (
	"context"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
)

func TestErrsExtraBranches(t *testing.T) {
	if Wrap(nil, "R", "m") != nil {
		t.Fatal("Wrap(nil) != nil")
	}
	srv := Server()
	reply, err := srv(func(context.Context, any) (any, error) { return "ok", nil })(context.Background(), nil)
	if err != nil || reply != "ok" {
		t.Fatalf("Server(ok) = %v, %v", reply, err)
	}
	wrapped := Wrap(kratoserrors.ServiceUnavailable("X", "down"), "R", "m")
	if wrapped.Code() != 503 {
		t.Fatalf("Wrap(kratos) code = %d, want 503", wrapped.Code())
	}
}
