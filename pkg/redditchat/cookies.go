package redditchat

import (
	"cmp"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"
)

type cookieKey struct {
	domain string
	path   string
	name   string
}

type CookieJar struct {
	jar     *cookiejar.Jar
	mu      sync.Mutex
	entries map[cookieKey]*http.Cookie
}

func NewCookieJar() (*CookieJar, error) {
	jar, err := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List})
	if err != nil {
		return nil, err
	}
	return &CookieJar{
		jar:     jar,
		entries: make(map[cookieKey]*http.Cookie),
	}, nil
}

func (j *CookieJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil || len(cookies) == 0 {
		return
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return
	}
	host := canonicalCookieHost(u.Hostname())
	if host == "" {
		return
	}
	valid := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c != nil && c.Name != "" {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	j.jar.SetCookies(u, valid)
	now := time.Now()
	for _, c := range valid {
		domain, hostOnly, ok := cookieDomainAndHostOnly(host, c.Domain)
		if !ok {
			continue
		}
		path := c.Path
		if !strings.HasPrefix(path, "/") {
			path = defaultCookiePath(u.Path)
		}
		key := cookieKey{domain: domain, path: path, name: c.Name}
		if c.MaxAge < 0 {
			delete(j.entries, key)
			continue
		}
		var expires time.Time
		if c.MaxAge > 0 {
			expires = now.Add(time.Duration(c.MaxAge) * time.Second)
		} else if !c.Expires.IsZero() {
			if !c.Expires.After(now) {
				delete(j.entries, key)
				continue
			}
			expires = c.Expires
		}
		storedDomain := domain
		if hostOnly {
			storedDomain = ""
		}
		j.entries[key] = &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Quoted:   c.Quoted,
			Domain:   storedDomain,
			Path:     path,
			Secure:   c.Secure,
			HttpOnly: c.HttpOnly,
			Expires:  expires,
		}
	}
}

func (j *CookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j == nil {
		return nil
	}
	return j.jar.Cookies(u)
}

func (j *CookieJar) RestoreCookies(u *url.URL, cookies []*http.Cookie) {
	if j == nil || u == nil || len(cookies) == 0 {
		return
	}
	normalized := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c == nil || c.Name == "" {
			continue
		}
		cp := *c
		if cp.Domain == "" && cp.Path == "" {
			if !strings.HasPrefix(cp.Name, "__Host-") {
				if baseDomain := parentCookieDomain(u.Hostname()); baseDomain != "" {
					cp.Domain = baseDomain
				}
			}
			cp.Path = "/"
			if u.Scheme == "https" {
				cp.Secure = true
			}
		} else if cp.Path == "" {
			cp.Path = "/"
		}
		normalized = append(normalized, &cp)
	}
	j.SetCookies(u, normalized)
}

func (j *CookieJar) Snapshot(u *url.URL) []*http.Cookie {
	if j == nil || u == nil {
		return nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil
	}
	host := canonicalCookieHost(u.Hostname())
	if host == "" {
		return nil
	}
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]*http.Cookie, 0, len(j.entries))
	for key, c := range j.entries {
		if !c.Expires.IsZero() && !c.Expires.After(now) {
			delete(j.entries, key)
			continue
		}
		if c.Domain == "" {
			if key.domain != host {
				continue
			}
		} else if !cookieDomainMatches(host, c.Domain) {
			continue
		}
		cp := *c
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *http.Cookie) int {
		if v := cmp.Compare(a.Name, b.Name); v != 0 {
			return v
		}
		if v := cmp.Compare(a.Domain, b.Domain); v != 0 {
			return v
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return out
}

func canonicalCookieHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func isCookieIP(host string) bool {
	return strings.ContainsAny(host, ":%") || net.ParseIP(host) != nil
}

func cookieDomainAndHostOnly(host, rawDomain string) (string, bool, bool) {
	if rawDomain == "" {
		return host, true, true
	}
	if isCookieIP(host) {
		if host != rawDomain {
			return "", false, false
		}
		return host, true, true
	}
	domain := strings.TrimPrefix(rawDomain, ".")
	if len(domain) == 0 || domain[0] == '.' || domain[len(domain)-1] == '.' {
		return "", false, false
	}
	for i := 0; i < len(domain); i++ {
		if domain[i] >= 0x80 {
			return "", false, false
		}
	}
	domain = strings.ToLower(domain)
	if ps := publicsuffix.List.PublicSuffix(domain); ps != "" && !strings.HasSuffix(domain, "."+ps) {
		if host == domain {
			return host, true, true
		}
		return "", false, false
	}
	if !cookieDomainMatches(host, domain) {
		return "", false, false
	}
	return domain, false, true
}

func cookieDomainMatches(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func parentCookieDomain(host string) string {
	host = canonicalCookieHost(host)
	if host == "" || isCookieIP(host) {
		return ""
	}
	eTLDPlusOne, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return eTLDPlusOne
}

func defaultCookiePath(urlPath string) string {
	if !strings.HasPrefix(urlPath, "/") {
		return "/"
	}
	if i := strings.LastIndex(urlPath, "/"); i > 0 {
		return urlPath[:i]
	}
	return "/"
}
