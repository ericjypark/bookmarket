package app

import (
	"net/http"
	"strconv"
	"strings"
)

type normalizedURL struct {
	original   string
	normalized string
}

var (
	errURLRequired = apiErr(http.StatusBadRequest, "BOOKMARK_URL_REQUIRED", "URL is required")
	errURLInvalid  = apiErr(http.StatusBadRequest, "BOOKMARK_URL_INVALID", "Invalid URL")
)

// normalizeBookmarkURL reproduces the Kotlin BookmarkUrlNormalizer, which
// relied on java.net.URI raw components:
//
//	scheme://host[:port]rawPath[?rawQuery]   (scheme and host lowercased, fragment and userinfo dropped)
//
// Inputs java.net.URI rejected with a syntax error (and which the old API
// answered with a 500) are rejected here with 400 BOOKMARK_URL_INVALID.
func normalizeBookmarkURL(raw string) (normalizedURL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return normalizedURL{}, errURLRequired
	}
	withScheme := trimmed
	if !strings.Contains(trimmed, "://") {
		withScheme = "https://" + trimmed
	}
	if !validURIChars(withScheme) {
		return normalizedURL{}, errURLInvalid
	}

	schemeEnd := strings.Index(withScheme, "://")
	scheme := strings.ToLower(withScheme[:schemeEnd])
	if scheme != "http" && scheme != "https" {
		return normalizedURL{}, errURLInvalid
	}
	rest := withScheme[schemeEnd+3:]
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest = rest[:i]
	}
	authorityEnd := strings.IndexAny(rest, "/?")
	authority, tail := rest, ""
	if authorityEnd >= 0 {
		authority, tail = rest[:authorityEnd], rest[authorityEnd:]
	}
	path, query := tail, ""
	if i := strings.IndexByte(tail, '?'); i >= 0 {
		path, query = tail[:i], tail[i:]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}

	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return normalizedURL{}, errURLInvalid
		}
		host, port = authority[:end+1], strings.TrimPrefix(authority[end+1:], ":")
		if authority[end+1:] != "" && !strings.HasPrefix(authority[end+1:], ":") {
			return normalizedURL{}, errURLInvalid
		}
	} else if i := strings.LastIndexByte(authority, ':'); i >= 0 {
		host, port = authority[:i], authority[i+1:]
	}
	host = strings.ToLower(host)
	if host == "" || !validHost(host) {
		return normalizedURL{}, errURLInvalid
	}
	portPart := ""
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 0 {
			return normalizedURL{}, errURLInvalid
		}
		portPart = ":" + strconv.Itoa(n)
	}
	return normalizedURL{
		original:   withScheme,
		normalized: scheme + "://" + host + portPart + path + query,
	}, nil
}

// validURIChars rejects characters java.net.URI refuses (space, controls,
// " < > \ ^ ` { | }) and malformed percent escapes.
func validURIChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return false
		}
		switch c {
		case '"', '<', '>', '\\', '^', '`', '{', '|', '}':
			return false
		case '%':
			if i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2]) {
				return false
			}
		}
	}
	return true
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// validHost accepts what java.net.URI parses as a server-based host:
// a bracketed IPv6 literal, an IPv4 address, or a hostname whose labels are
// alphanumeric/hyphen and whose last label starts with a letter.
func validHost(host string) bool {
	if strings.HasPrefix(host, "[") {
		return strings.HasSuffix(host, "]") && len(host) > 2
	}
	h := strings.TrimSuffix(host, ".")
	if h == "" {
		return false
	}
	labels := strings.Split(h, ".")
	if isIPv4(labels) {
		return true
	}
	for _, label := range labels {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	return last[0] >= 'a' && last[0] <= 'z'
}

func isIPv4(labels []string) bool {
	if len(labels) != 4 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 3 {
			return false
		}
		n, err := strconv.Atoi(l)
		if err != nil || n > 255 {
			return false
		}
	}
	return true
}
