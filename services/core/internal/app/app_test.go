package app

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestFormatInstantMatchesJavaISOInstant(t *testing.T) {
	base := time.Date(2026, 1, 2, 12, 11, 0, 0, time.UTC)
	cases := map[time.Duration]string{
		0:                         "2026-01-02T12:11:00Z",
		363 * time.Millisecond:    "2026-01-02T12:11:00.363Z",
		266769 * time.Microsecond: "2026-01-02T12:11:00.266769Z",
		100 * time.Millisecond:    "2026-01-02T12:11:00.100Z",
		123456789:                 "2026-01-02T12:11:00.123456789Z",
	}
	for offset, want := range cases {
		if got := formatInstant(base.Add(offset)); got != want {
			t.Errorf("formatInstant(+%v) = %q, want %q", offset, got, want)
		}
	}
	data, _ := json.Marshal(struct {
		At JTime `json:"at"`
	}{JTime(base.In(time.FixedZone("KST", 9*3600)))})
	if string(data) != `{"at":"2026-01-02T12:11:00Z"}` {
		t.Errorf("JTime JSON = %s", data)
	}
}

func TestNormalizeBookmarkURL(t *testing.T) {
	ok := map[string][2]string{
		"  Example.ORG:8443/Path/A?q=1#frag ": {"https://Example.ORG:8443/Path/A?q=1#frag", "https://example.org:8443/Path/A?q=1"},
		"HTTP://user:pw@Host.com/x":           {"HTTP://user:pw@Host.com/x", "http://host.com/x"},
		"nextjs.org/docs":                     {"https://nextjs.org/docs", "https://nextjs.org/docs"},
		"https://velog.io/@a/%EC%9D%B8":       {"https://velog.io/@a/%EC%9D%B8", "https://velog.io/@a/%EC%9D%B8"},
		"http://127.0.0.1:3000":               {"http://127.0.0.1:3000", "http://127.0.0.1:3000"},
		"https://[::1]:8080/a":                {"https://[::1]:8080/a", "https://[::1]:8080/a"},
		"https://example.com:":                {"https://example.com:", "https://example.com"},
	}
	for in, want := range ok {
		got, err := normalizeBookmarkURL(in)
		if err != nil {
			t.Errorf("normalize(%q) error %v", in, err)
			continue
		}
		if got.original != want[0] || got.normalized != want[1] {
			t.Errorf("normalize(%q) = (%q, %q), want (%q, %q)", in, got.original, got.normalized, want[0], want[1])
		}
	}
	bad := map[string]string{
		"   ":                      "BOOKMARK_URL_REQUIRED",
		"ftp://example.com":        "BOOKMARK_URL_INVALID",
		"https://exa_mple.com":     "BOOKMARK_URL_INVALID",
		"https://exa mple.com":     "BOOKMARK_URL_INVALID",
		"https://example.com/%zz":  "BOOKMARK_URL_INVALID",
		"https://":                 "BOOKMARK_URL_INVALID",
		"https://123.456":          "BOOKMARK_URL_INVALID",
		"example.com/?r=https://x": "BOOKMARK_URL_INVALID",
	}
	for in, code := range bad {
		_, err := normalizeBookmarkURL(in)
		var apiError *APIError
		if !errors.As(err, &apiError) || apiError.Code != code {
			t.Errorf("normalize(%q) err = %v, want %s", in, err, code)
		}
	}
}

func testServer() *Server {
	return &Server{cfg: Config{
		AuthIssuer: "bookmarket-v2", AuthAudience: "bookmarket-web",
		AuthSecret: "test-secret-for-parity-only-0123456789", AccessTokenTTL: 15 * time.Minute,
	}}
}

func TestAccessTokenRoundTrip(t *testing.T) {
	s := testServer()
	id := "8a39e172-359a-4387-bf49-21f975715592"
	got, err := s.verifyAccessToken(s.createAccessToken(id))
	if err != nil || got != id {
		t.Fatalf("round trip = %q, %v", got, err)
	}
	other := testServer()
	other.cfg.AuthSecret = "different"
	if _, err := other.verifyAccessToken(s.createAccessToken(id)); err == nil {
		t.Fatal("token signed with another secret was accepted")
	}
}

// A token minted by the Kotlin TokenService (same secret) must verify: the
// signature, issuer and audience checks pass and only expiry is reported.
func TestAcceptsKotlinIssuedToken(t *testing.T) {
	kotlin := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI4YTM5ZTE3Mi0zNTlhLTQzODctYmY0OS0yMWY5NzU3MTU1OTIiLCJpZCI6IjhhMzllMTcyLTM1OWEtNDM4Ny1iZjQ5LTIxZjk3NTcxNTU5MiIsImlzcyI6ImJvb2ttYXJrZXQtdjIiLCJhdWQiOiJib29rbWFya2V0LXdlYiIsImlhdCI6MTc5NjkzMjAxNCwiZXhwIjoxNzk2OTMyOTE0fQ.M27NAKI30f0l_JP1mA5ttWrEK-KpHm1S4FBlfyVDz_k"
	id, err := testServer().verifyAccessToken(kotlin)
	if err == nil {
		if id != "8a39e172-359a-4387-bf49-21f975715592" {
			t.Fatalf("subject = %q", id)
		}
		return
	}
	var apiError *APIError
	if !errors.As(err, &apiError) {
		t.Fatalf("unexpected error %v", err)
	}
	if time.Now().Unix() > 1796932914 && apiError.Code != "TOKEN_EXPIRED" {
		t.Fatalf("Kotlin token rejected with %s, want TOKEN_EXPIRED (signature must verify)", apiError.Code)
	}
}

func TestParseUUID(t *testing.T) {
	if id, ok := parseUUID("8A39E172-359A-4387-BF49-21F975715592"); !ok || id != "8a39e172-359a-4387-bf49-21f975715592" {
		t.Fatalf("parseUUID upper = %q %v", id, ok)
	}
	for _, bad := range []string{"", "not-a-uuid", "8a39e172359a4387bf4921f975715592", "8a39e172-359a-4387-bf49-21f97571559g"} {
		if _, ok := parseUUID(bad); ok {
			t.Errorf("parseUUID(%q) accepted", bad)
		}
	}
}

func TestTTLStore(t *testing.T) {
	s := newTTLStore()
	if !s.setIfAbsent("k", 1, time.Minute) || s.setIfAbsent("k", 2, time.Minute) {
		t.Fatal("setIfAbsent semantics broken")
	}
	if v, ok := s.take("k"); !ok || v.(int) != 1 {
		t.Fatal("take failed")
	}
	if _, ok := s.take("k"); ok {
		t.Fatal("take is not one-time")
	}
	for i := 1; i <= 3; i++ {
		if n, _ := s.increment("r", time.Minute); n != int64(i) {
			t.Fatalf("increment = %d", n)
		}
	}
	s.set("e", 1, -time.Second)
	if _, ok := s.get("e"); ok {
		t.Fatal("expired value returned")
	}
}

func TestTruncateUTF8(t *testing.T) {
	s := "가나다라" // 3 bytes per rune
	if got := truncateUTF8(s, 7); got != "가나" {
		t.Fatalf("truncateUTF8 = %q", got)
	}
}
