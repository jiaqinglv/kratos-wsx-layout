package redirect

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestNewAndValidStatus(t *testing.T) {
	for _, code := range []int{301, 302, 303, 307, 308} {
		if !ValidStatus(code) {
			t.Fatalf("ValidStatus(%d) = false", code)
		}
		got, err := New(" /v2/todos ", code)
		if err != nil {
			t.Fatalf("New(%d) error = %v", code, err)
		}
		if got.Location() != "/v2/todos" || got.StatusCode() != code {
			t.Fatalf("New(%d) = %q, %d", code, got.Location(), got.StatusCode())
		}
		if loc, status := got.Redirect(); loc != "/v2/todos" || status != code {
			t.Fatalf("Redirect() = %q, %d", loc, status)
		}
		if !strings.Contains(got.Error(), "/v2/todos") {
			t.Fatalf("Error() = %q", got.Error())
		}
	}
	for _, code := range []int{0, 200, 300, 304, 399, 404, 500} {
		if ValidStatus(code) {
			t.Fatalf("ValidStatus(%d) = true", code)
		}
		if _, err := New("/v2", code); !errors.Is(err, ErrInvalidStatus) {
			t.Fatalf("New(status %d) error = %v, want ErrInvalidStatus", code, err)
		}
	}
	if _, err := New("", http.StatusPermanentRedirect); !errors.Is(err, ErrEmptyLocation) {
		t.Fatalf("New(empty) error = %v, want ErrEmptyLocation", err)
	}
	if _, err := New("   ", http.StatusPermanentRedirect); !errors.Is(err, ErrEmptyLocation) {
		t.Fatalf("New(blank) error = %v, want ErrEmptyLocation", err)
	}
}

func TestHelpers(t *testing.T) {
	cases := []struct {
		name string
		err  *Error
		code int
	}{
		{"moved", MovedPermanently(" /v2 "), http.StatusMovedPermanently},
		{"found", Found("/v2"), http.StatusFound},
		{"see other", SeeOther("/v2"), http.StatusSeeOther},
		{"temporary", TemporaryRedirect("/v2"), http.StatusTemporaryRedirect},
		{"permanent", PermanentRedirect("/v2"), http.StatusPermanentRedirect},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatal("helper returned nil")
			}
			if tc.err.StatusCode() != tc.code {
				t.Fatalf("StatusCode() = %d, want %d", tc.err.StatusCode(), tc.code)
			}
			if tc.err.Location() == "" {
				t.Fatal("Location() = empty")
			}
			loc, code := tc.err.Redirect()
			if loc != tc.err.Location() || code != tc.code {
				t.Fatalf("Redirect() = %q, %d", loc, code)
			}
			if tc.err.Error() == "" {
				t.Fatal("Error() = empty")
			}
		})
	}
}

func TestNilReceiver(t *testing.T) {
	var err *Error
	if err.Error() != "redirect" {
		t.Fatalf("nil Error() = %q", err.Error())
	}
	if loc, code := err.Redirect(); loc != "" || code != 0 {
		t.Fatalf("nil Redirect() = %q, %d", loc, code)
	}
	if err.Location() != "" || err.StatusCode() != 0 {
		t.Fatalf("nil getters = %q, %d", err.Location(), err.StatusCode())
	}
	if reflectType := any(err); reflectType == nil {
		t.Fatal("typed nil lost")
	}
}

func TestValidateLocation(t *testing.T) {
	cases := []struct {
		name     string
		location string
		want     error
	}{
		{"empty", "", ErrEmptyLocation},
		{"blank", "   ", ErrEmptyLocation},
		{"crlf", "/v2\r\nLocation: https://evil.example", ErrInvalidLocation},
		{"del control", "/v2\x7f", ErrInvalidLocation},
		{"invalid escape", "/bad%zz", ErrInvalidLocation},
		{"javascript scheme", "javascript:alert(1)", ErrInvalidLocation},
		{"mailto scheme", " mailto:user@example.com ", ErrInvalidLocation},
		{"protocol relative", "//evil.example/v2", ErrInvalidLocation},
		{"relative path", "/v2/todos?x=1", nil},
		{"external https", "https://example.com/v2", nil},
		{"external http", "http://example.com/v2", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLocation(tc.location)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("ValidateLocation(%q) = %v", tc.location, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("ValidateLocation(%q) = %v, want %v", tc.location, err, tc.want)
			}
		})
	}
	if _, err := New("/v2\r\nLocation: /evil", http.StatusTemporaryRedirect); !errors.Is(err, ErrInvalidLocation) {
		t.Fatalf("New(control char) = %v, want ErrInvalidLocation", err)
	}
	if _, err := New("javascript:alert(1)", http.StatusFound); !errors.Is(err, ErrInvalidLocation) {
		t.Fatalf("New(unsafe scheme) = %v, want ErrInvalidLocation", err)
	}
}

func TestErrorValid(t *testing.T) {
	var nilErr *Error
	if err := nilErr.Valid(); !errors.Is(err, ErrEmptyLocation) {
		t.Fatalf("nil Valid() = %v", err)
	}
	if err := MovedPermanently("").Valid(); !errors.Is(err, ErrEmptyLocation) {
		t.Fatalf("blank Valid() = %v", err)
	}
	if err := MovedPermanently("/v2\r\nX-Evil: 1").Valid(); !errors.Is(err, ErrInvalidLocation) {
		t.Fatalf("control Valid() = %v", err)
	}
	if err := (&Error{location: "/v2", status: http.StatusOK}).Valid(); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("status Valid() = %v", err)
	}
	if err := PermanentRedirect("https://example.com/v2").Valid(); err != nil {
		t.Fatalf("valid external Valid() = %v", err)
	}
}

func TestConvenienceConstructorsRejectInvalidLocationAtConsumption(t *testing.T) {
	constructors := map[string]func(string) *Error{
		"moved":     MovedPermanently,
		"found":     Found,
		"see other": SeeOther,
		"temporary": TemporaryRedirect,
		"permanent": PermanentRedirect,
	}
	for name, ctor := range constructors {
		t.Run(name, func(t *testing.T) {
			if got := ctor(""); got == nil || !errors.Is(got.Valid(), ErrEmptyLocation) {
				t.Fatalf("%s(\"\") Valid() = %v", name, got.Valid())
			}
			if got := ctor("   "); got == nil || !errors.Is(got.Valid(), ErrEmptyLocation) {
				t.Fatalf("%s(blank) Valid() = %v", name, got.Valid())
			}
			if got := ctor("/v2\r\nX: y"); got == nil || !errors.Is(got.Valid(), ErrInvalidLocation) {
				t.Fatalf("%s(control) Valid() = %v", name, got.Valid())
			}
		})
	}
}
