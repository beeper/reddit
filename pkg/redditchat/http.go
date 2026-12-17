package redditchat

import (
	"net/http"
	"time"

	"github.com/imroc/req/v3"
)

var ChromeTransport http.RoundTripper = req.C().ImpersonateChrome().DisableHTTP3().GetTransport()

func NewHTTPClient(jar http.CookieJar, timeout time.Duration) *http.Client {
	return &http.Client{Jar: jar, Timeout: timeout, Transport: ChromeTransport}
}
