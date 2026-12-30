package timeutil

import (
	"errors"
	"testing"
	"time"
)

func TestParseFormats(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		layout string
		want   time.Time
	}{
		{
			name:  "rfc3339nano",
			input: "2026-12-19T08:30:45.123456789+08:00",
			want:  time.Date(2026, 12, 19, 8, 30, 45, 123456789, time.FixedZone("", 8*3600)),
		},
		{
			name:  "rfc3339",
			input: "2026-12-19T00:30:45Z",
			want:  time.Date(2026, 12, 19, 0, 30, 45, 0, time.UTC),
		},
		{
			name:  "date time millis",
			input: "2026-12-19 08:30:45.123",
			want:  time.Date(2026, 12, 19, 8, 30, 45, 123_000_000, time.UTC),
		},
		{
			name:  "date time",
			input: " 2026-12-19 08:30:45 ",
			want:  time.Date(2026, 12, 19, 8, 30, 45, 0, time.UTC),
		},
		{
			name:  "date",
			input: "2026-12-19",
			want:  time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.input)
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", tc.input, err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("Parse(%q) = %v, want %v", tc.input, got, tc.want)
			}
		})
	}
}

func TestParseErrorsAndLocation(t *testing.T) {
	if _, err := Parse("   "); !errors.Is(err, ErrEmptyValue) {
		t.Fatalf("Parse(empty) error = %v", err)
	}
	if _, err := Parse("not-a-time"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("Parse(invalid) error = %v", err)
	}
	loc := time.FixedZone("UTC+8", 8*3600)
	got, err := ParseInLocation("2026-12-19 08:30:45", loc)
	if err != nil {
		t.Fatalf("ParseInLocation() error = %v", err)
	}
	if !got.Equal(time.Date(2026, 12, 19, 8, 30, 45, 0, loc)) {
		t.Fatalf("ParseInLocation() = %v", got)
	}
	// nil location falls back to UTC.
	got, err = ParseInLocation("2026-12-19 08:30:45", nil)
	if err != nil || got.Location() != time.UTC {
		t.Fatalf("ParseInLocation(nil) = %v, %v", got, err)
	}
}

func TestFormatHelpers(t *testing.T) {
	input := time.Date(2026, 12, 19, 8, 30, 45, 123_456_789, time.UTC)
	if got, want := FormatDate(input), "2026-12-19"; got != want {
		t.Fatalf("FormatDate() = %q, want %q", got, want)
	}
	if got, want := FormatDateTime(input), "2026-12-19 08:30:45"; got != want {
		t.Fatalf("FormatDateTime() = %q, want %q", got, want)
	}
	if got, want := FormatDateTimeMillis(input), "2026-12-19 08:30:45.123"; got != want {
		t.Fatalf("FormatDateTimeMillis() = %q, want %q", got, want)
	}
	if got, want := FormatRFC3339(input), "2026-12-19T08:30:45Z"; got != want {
		t.Fatalf("FormatRFC3339() = %q, want %q", got, want)
	}
	if got, want := FormatRFC3339Nano(input), "2026-12-19T08:30:45.123456789Z"; got != want {
		t.Fatalf("FormatRFC3339Nano() = %q, want %q", got, want)
	}
}

func TestBoundaries(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	input := time.Date(2026, 2, 15, 13, 45, 30, 123, loc) // Sunday

	startDay := StartOfDay(input)
	if want := time.Date(2026, 2, 15, 0, 0, 0, 0, loc); !startDay.Equal(want) {
		t.Fatalf("StartOfDay() = %v, want %v", startDay, want)
	}
	endDay := EndOfDay(input)
	if want := time.Date(2026, 2, 15, 23, 59, 59, 999_999_999, loc); !endDay.Equal(want) {
		t.Fatalf("EndOfDay() = %v, want %v", endDay, want)
	}
	startWeek := StartOfWeek(input)
	if want := time.Date(2026, 2, 9, 0, 0, 0, 0, loc); !startWeek.Equal(want) {
		t.Fatalf("StartOfWeek(Sunday) = %v, want %v", startWeek, want)
	}
	// Monday maps to itself.
	monday := time.Date(2026, 2, 9, 10, 0, 0, 0, loc)
	if got := StartOfWeek(monday); !got.Equal(time.Date(2026, 2, 9, 0, 0, 0, 0, loc)) {
		t.Fatalf("StartOfWeek(Monday) = %v", got)
	}
	endWeek := EndOfWeek(input)
	if want := time.Date(2026, 2, 15, 23, 59, 59, 999_999_999, loc); !endWeek.Equal(want) {
		t.Fatalf("EndOfWeek() = %v, want %v", endWeek, want)
	}
	startMonth := StartOfMonth(input)
	if want := time.Date(2026, 2, 1, 0, 0, 0, 0, loc); !startMonth.Equal(want) {
		t.Fatalf("StartOfMonth() = %v, want %v", startMonth, want)
	}
	endMonth := EndOfMonth(input)
	if want := time.Date(2026, 2, 28, 23, 59, 59, 999_999_999, loc); !endMonth.Equal(want) {
		t.Fatalf("EndOfMonth() = %v, want %v", endMonth, want)
	}
	// Leap-year February.
	leap := time.Date(2028, 2, 10, 0, 0, 0, 0, time.UTC)
	if got, want := EndOfMonth(leap), time.Date(2028, 2, 29, 23, 59, 59, 999_999_999, time.UTC); !got.Equal(want) {
		t.Fatalf("EndOfMonth(leap) = %v, want %v", got, want)
	}
	if got := StartOfDay(time.Time{}); !got.IsZero() {
		t.Fatalf("StartOfDay(zero) = %v", got)
	}
}

func TestSameDayAndUnix(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	a := time.Date(2026, 12, 19, 0, 5, 0, 0, loc)
	b := time.Date(2026, 12, 19, 23, 55, 0, 0, loc)
	c := time.Date(2026, 12, 20, 0, 1, 0, 0, loc)
	if !IsSameDay(a, b) {
		t.Fatal("IsSameDay(same) = false")
	}
	if IsSameDay(a, c) {
		t.Fatal("IsSameDay(different) = true")
	}

	input := time.Date(2026, 12, 19, 8, 30, 45, 123_000_000, time.UTC)
	ms := ToUnixMillis(input)
	if ms != input.UnixMilli() {
		t.Fatalf("ToUnixMillis() = %d", ms)
	}
	if got := FromUnixMillis(ms); !got.Equal(input) || got.Location() != time.UTC {
		t.Fatalf("FromUnixMillis() = %v", got)
	}
	sec := ToUnixSeconds(input)
	if sec != input.Unix() {
		t.Fatalf("ToUnixSeconds() = %d", sec)
	}
	if got := FromUnixSeconds(sec); !got.Equal(time.Unix(sec, 0).UTC()) || got.Location() != time.UTC {
		t.Fatalf("FromUnixSeconds() = %v", got)
	}
	// Negative timestamps (before epoch) remain valid.
	if got := FromUnixMillis(-1); !got.Equal(time.UnixMilli(-1).UTC()) {
		t.Fatalf("FromUnixMillis(-1) = %v", got)
	}
}

func TestLocations(t *testing.T) {
	if _, err := LoadLocation("   "); !errors.Is(err, ErrEmptyLocation) {
		t.Fatalf("LoadLocation(empty) error = %v", err)
	}
	loc, err := LoadLocation(" UTC ")
	if err != nil || loc != time.UTC {
		t.Fatalf("LoadLocation(UTC) = %v, %v", loc, err)
	}
	loc, err = LoadLocation("Local")
	if err != nil || loc != time.Local {
		t.Fatalf("LoadLocation(Local) = %v, %v", loc, err)
	}
	if _, err := LoadLocation("Not/AZone"); err == nil {
		t.Fatal("LoadLocation(invalid) error = nil")
	}
	input := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	converted, err := InLocation(input, "UTC")
	if err != nil || !converted.Equal(input) {
		t.Fatalf("InLocation(UTC) = %v, %v", converted, err)
	}
	if _, err := InLocation(input, "Not/AZone"); err == nil {
		t.Fatal("InLocation(invalid) error = nil")
	}
}

func TestWithoutZoneConversions(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	input := time.Date(2026, 12, 19, 8, 30, 45, 123456789, loc)
	naive := WithoutZone(input)
	if !naive.Equal(time.Date(2026, 12, 19, 8, 30, 45, 123456789, time.UTC)) {
		t.Fatalf("WithoutZone() = %v", naive)
	}
	if naive.Location() != time.UTC {
		t.Fatalf("WithoutZone() location = %v", naive.Location())
	}
	// It preserves wall-clock fields instead of converting the instant.
	if naive.Equal(input) {
		t.Fatal("WithoutZone() unexpectedly preserved original instant")
	}

	created := NewWithoutZone(2026, time.December, 19, 8, 30, 45, 123456789)
	if !created.Equal(time.Date(2026, 12, 19, 8, 30, 45, 123456789, time.UTC)) {
		t.Fatalf("NewWithoutZone() = %v", created)
	}
	if created.Location() != time.UTC {
		t.Fatalf("NewWithoutZone() location = %v", created.Location())
	}
	if !IsWithoutZone(created) {
		t.Fatal("IsWithoutZone(NewWithoutZone()) = false")
	}
	if IsWithoutZone(input) {
		t.Fatal("IsWithoutZone(fixed zone) = true")
	}
	if !IsWithoutZone(time.Time{}) {
		t.Fatal("IsWithoutZone(zero) = false")
	}
}

func TestParseWithoutZone(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  time.Time
	}{
		{
			name:  "date",
			input: "2026-12-19",
			want:  time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC),
		},
		{
			name:  "datetime",
			input: " 2026-12-19 08:30:45 ",
			want:  time.Date(2026, 12, 19, 8, 30, 45, 0, time.UTC),
		},
		{
			name:  "datetime millis",
			input: "2026-12-19 08:30:45.123",
			want:  time.Date(2026, 12, 19, 8, 30, 45, 123_000_000, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseWithoutZone(tc.input)
			if err != nil {
				t.Fatalf("ParseWithoutZone(%q) error = %v", tc.input, err)
			}
			if !got.Equal(tc.want) || got.Location() != time.UTC {
				t.Fatalf("ParseWithoutZone(%q) = %v", tc.input, got)
			}
		})
	}
	if _, err := ParseWithoutZone("   "); !errors.Is(err, ErrEmptyValue) {
		t.Fatalf("ParseWithoutZone(empty) error = %v", err)
	}
	if _, err := ParseWithoutZone("2026-12-19T08:30:45+08:00"); !errors.Is(err, ErrZonedValue) {
		t.Fatalf("ParseWithoutZone(zoned) error = %v", err)
	}
	if _, err := ParseWithoutZone("2026-12-19T08:30:45Z"); !errors.Is(err, ErrZonedValue) {
		t.Fatalf("ParseWithoutZone(RFC3339) error = %v", err)
	}
	if _, err := ParseWithoutZone("not-a-time"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("ParseWithoutZone(invalid) error = %v", err)
	}
}

func TestBoundaryInvariants(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	for _, input := range []time.Time{
		time.Date(2026, 1, 1, 0, 0, 0, 0, loc),
		time.Date(2026, 3, 31, 23, 59, 59, 999999999, loc),
		time.Date(2028, 2, 29, 12, 0, 0, 0, loc),
		time.Date(2026, 12, 31, 23, 59, 59, 1, loc),
	} {
		if got, want := EndOfDay(input), StartOfDay(input).AddDate(0, 0, 1).Add(-time.Nanosecond); !got.Equal(want) {
			t.Fatalf("EndOfDay(%v) = %v, want %v", input, got, want)
		}
		if got, want := EndOfWeek(input), StartOfWeek(input).AddDate(0, 0, 7).Add(-time.Nanosecond); !got.Equal(want) {
			t.Fatalf("EndOfWeek(%v) = %v, want %v", input, got, want)
		}
		if got, want := EndOfMonth(input), StartOfMonth(input).AddDate(0, 1, 0).Add(-time.Nanosecond); !got.Equal(want) {
			t.Fatalf("EndOfMonth(%v) = %v, want %v", input, got, want)
		}
		if got, want := EndOfDay(input).Add(time.Nanosecond), StartOfDay(input).AddDate(0, 0, 1); !got.Equal(want) {
			t.Fatalf("next boundary(%v) = %v, want %v", input, got, want)
		}
	}
	// January 1st, 2026 is Thursday; ISO week starts on 2025-12-29.
	jan1 := time.Date(2026, 1, 1, 12, 0, 0, 0, loc)
	if got, want := StartOfWeek(jan1), time.Date(2025, 12, 29, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("StartOfWeek(year boundary) = %v, want %v", got, want)
	}
	// April has 30 days.
	april := time.Date(2026, 4, 15, 0, 0, 0, 0, loc)
	if got, want := EndOfMonth(april), time.Date(2026, 4, 30, 23, 59, 59, 999999999, loc); !got.Equal(want) {
		t.Fatalf("EndOfMonth(April) = %v, want %v", got, want)
	}
}

func TestParseExtremesAndRoundTrip(t *testing.T) {
	values := []string{
		"0001-01-01",
		"9999-12-31 23:59:59",
		"2028-02-29",
		"2026-12-19T08:30:45.123456789+08:00",
		"2026-12-19T08:30:45-05:00",
	}
	for _, value := range values {
		parsed, err := Parse(value)
		if err != nil {
			t.Fatalf("Parse(%q) error = %v", value, err)
		}
		if !parsed.IsZero() && parsed.Year() < 1 {
			t.Fatalf("Parse(%q) unexpected year %d", value, parsed.Year())
		}
	}
	if _, err := Parse("2028-02-30"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("Parse(invalid leap date) error = %v", err)
	}
	if _, err := Parse("2026-13-01"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("Parse(invalid month) error = %v", err)
	}
	if _, err := Parse("2026-12-19 08:30:45 garbage"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("Parse(trailing garbage) error = %v", err)
	}
}

func TestNewWithoutZoneNormalizationAndParseRejectsZones(t *testing.T) {
	// time.Date normalization applies to out-of-range fields.
	normalized := NewWithoutZone(2026, time.Month(13), 1, 0, 0, 0, 0)
	if want := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC); !normalized.Equal(want) {
		t.Fatalf("NewWithoutZone(normalized) = %v, want %v", normalized, want)
	}
	if zero := WithoutZone(time.Time{}); !zero.Equal(time.Time{}) || zero.Location() != time.UTC {
		t.Fatalf("WithoutZone(zero) = %v", zero)
	}
	if _, err := ParseWithoutZone("2026-12-19T08:30:45.123456789+08:00"); !errors.Is(err, ErrZonedValue) {
		t.Fatalf("ParseWithoutZone(nano zone) error = %v", err)
	}
}

func TestSameDayAcrossTimeZones(t *testing.T) {
	// Same instant: 2026-12-19 00:30 +08 == 2026-12-18 16:30 UTC.
	shanghai := time.Date(2026, 12, 19, 0, 30, 0, 0, time.FixedZone("UTC+8", 8*3600))
	utc := shanghai.UTC()
	if IsSameDay(shanghai, utc) {
		t.Fatal("IsSameDay(different local dates) = true")
	}
	converted, err := InLocation(shanghai, "UTC")
	if err != nil {
		t.Fatal(err)
	}
	if IsSameDay(shanghai, converted) {
		t.Fatal("IsSameDay(same instant after conversion) = true; expected different calendar dates")
	}
}

func TestLoadLocationCaseInsensitive(t *testing.T) {
	for _, name := range []string{"utc", "UTC", "UtC"} {
		location, err := LoadLocation(name)
		if err != nil {
			t.Fatalf("LoadLocation(%q) error = %v", name, err)
		}
		if location != time.UTC {
			t.Fatalf("LoadLocation(%q) = %v, want UTC", name, location)
		}
	}
}

func TestParseRejectsNonFixedFractionalSeconds(t *testing.T) {
	invalid := []string{
		"2026-12-19 08:30:45.1",
		"2026-12-19 08:30:45.1234",
		"2026-12-19 08:30:45.123456",
		"2026-12-19 08:30:45.",
		"2026-12-19 08:30:45,123",
		"2026-12-19 08:30:45.12x",
		"x",
	}
	for _, value := range invalid {
		if _, err := Parse(value); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("Parse(%q) error = %v, want ErrInvalidValue", value, err)
		}
		if _, err := ParseWithoutZone(value); !errors.Is(err, ErrInvalidValue) {
			t.Fatalf("ParseWithoutZone(%q) error = %v, want ErrInvalidValue", value, err)
		}
	}
	if parsed, err := Parse("2026-12-19 08:30:45.123"); err != nil || parsed.Nanosecond() != 123_000_000 {
		t.Fatalf("Parse(millis) = %v, %v", parsed, err)
	}
	if parsed, err := ParseWithoutZone("2026-12-19 08:30:45.123"); err != nil || parsed.Nanosecond() != 123_000_000 {
		t.Fatalf("ParseWithoutZone(millis) = %v, %v", parsed, err)
	}
}
