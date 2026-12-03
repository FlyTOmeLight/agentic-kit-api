package opsquery

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDecodeCursor(t *testing.T) {
	want := Cursor{Time: time.Unix(10, 123000).UTC(), ID: "id|with-delimiter"}
	raw := EncodeCursor(want.Time.In(time.FixedZone("offset", 3600)), want.ID)
	if got, err := DecodeCursor(raw); got != want || err != nil {
		t.Fatalf("round trip = %+v, %v, want %+v", got, err, want)
	}
	if got, err := DecodeCursor(""); got != (Cursor{}) || err != nil {
		t.Fatalf("empty cursor = %+v, %v", got, err)
	}
	for _, value := range []string{"missing-separator", "abc|id", "-1000|id", "1|id", "1000|", "1000|" + strings.Repeat("x", 129)} {
		raw := base64.RawURLEncoding.EncodeToString([]byte(value))
		if _, err := DecodeCursor(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("DecodeCursor(%q) = %v", value, err)
		}
	}
	for _, value := range []string{"%", strings.Repeat("a", 257)} {
		if _, err := DecodeCursor(value); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid encoding or length accepted: %v", err)
		}
	}
}

func TestParse(t *testing.T) {
	defaults, _, err := Parse("")
	if err != nil || defaults != (Filter{Limit: 50}) {
		t.Fatalf("defaults = %+v, %v", defaults, err)
	}
	bounds, _, err := Parse("limit=100&minAgeSeconds=31536000&tenantID=tenant&projectID=project&ownerID=owner")
	want := Filter{Limit: 100, MinAgeSeconds: 31536000, TenantID: "tenant", ProjectID: "project", OwnerID: "owner"}
	if err != nil || bounds != want {
		t.Fatalf("bounds = %+v, %v", bounds, err)
	}
	for _, raw := range []string{
		"limit=0", "limit=101", "limit=", "minAgeSeconds=-1", "minAgeSeconds=31536001",
		"minAgeSeconds=", "projectID=project", "ownerID=owner", "tenantID=%ZZ", "tenantId=typo",
	} {
		if _, _, err := Parse(raw); !errors.Is(err, ErrInvalid) {
			t.Errorf("Parse(%q) = %v", raw, err)
		}
	}
	if _, _, err := Parse("status=Pending&opType=Create", "status", "opType"); err != nil {
		t.Fatalf("Parse extra keys = %v", err)
	}
}

func TestSanitizeError(t *testing.T) {
	raw := "get https://example.test/run?key=secret-query&foo=secret-foo#part Bearer secret-bearer\n" +
		"Authorization: Basic secret-auth\nX-Api-Key: secret-header\n" +
		`{"api_key":"secret-json","access_token":"secret-access","password":"secret-pwd"}` + "\n" +
		"API_KEY=secret-api apikey=secret-ak key='secret key' token=\"secret token\" sk-secretkey12345\n" +
		strings.Repeat("字", 600)
	got := SanitizeError(raw)
	if strings.Contains(got, "secret") || !utf8.ValidString(got) || utf8.RuneCountInString(got) != 512 ||
		!strings.HasSuffix(got, "...") ||
		!strings.HasPrefix(got, "get https://example.test/run?[redacted]#part Bearer [redacted]\n"+
			"Authorization: [redacted]\nX-Api-Key: [redacted]\n"+
			`{"api_key=[redacted],"access_token=[redacted],"password=[redacted]}`+"\n"+
			"API_KEY=[redacted] apikey=[redacted] key=[redacted] token=[redacted] sk-[redacted]\n") {
		t.Fatalf("invalid preview: %q", got)
	}
	exact := strings.Repeat("字", 512)
	if got := SanitizeError(exact); got != exact {
		t.Fatal("512 characters should be kept")
	}
}
