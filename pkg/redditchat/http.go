package redditchat

import (
	"net/http"
	"time"

	"github.com/imroc/req/v3"
)

const (
	chromeClientHintUA       = `"Chromium";v="148", "Google Chrome";v="148", "Not/A)Brand";v="99"`
	chromeClientHintPlatform = `"Linux"`
)

type chromeHeaders struct {
	next http.RoundTripper
}

func (t chromeHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", DefaultRedditUserAgent)
	r.Header.Set("Sec-Ch-Ua", chromeClientHintUA)
	r.Header.Set("Sec-Ch-Ua-Mobile", "?0")
	r.Header.Set("Sec-Ch-Ua-Platform", chromeClientHintPlatform)
	if r.Header.Get("Accept-Language") == "" {
		r.Header.Set("Accept-Language", "en-US,en;q=0.9")
	}
	return t.next.RoundTrip(r)
}

var ChromeTransport http.RoundTripper = chromeHeaders{req.C().ImpersonateChrome().DisableHTTP3().GetTransport()}

func NewHTTPClient(jar http.CookieJar, timeout time.Duration) *http.Client {
	return &http.Client{Jar: jar, Timeout: timeout, Transport: ChromeTransport}
}
