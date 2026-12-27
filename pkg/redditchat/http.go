package redditchat

import (
	"bufio"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/imroc/req/v3"
	"github.com/imroc/req/v3/http2"
	"github.com/klauspost/compress/zstd"
	utls "github.com/refraction-networking/utls"
	"go.mau.fi/util/exhttp"
)

const (
	chromeClientHintUA       = `"Google Chrome";v="155", "Chromium";v="155", "Not(A:Brand";v="24"`
	chromeClientHintPlatform = `"Linux"`
	chromeAcceptEncoding     = "gzip, deflate, br, zstd"
	chromeAcceptLanguage     = "en-US,en;q=0.9"
	chromeDocumentAccept     = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"
	chromeImageAccept        = "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8"
	chromeFetchPriority      = "u=1, i"
	chromeDocumentPriority   = "u=0, i"
	clientHTTPErrorPrefix    = "error from client: "
	maxResponseBodyBytes     = 10 << 20
	maxZstdWindowBytes       = 8 << 20
)

var chromeHTTP2Settings = []http2.Setting{
	{ID: http2.SettingHeaderTableSize, Val: 65536},
	{ID: http2.SettingEnablePush, Val: 0},
	{ID: http2.SettingInitialWindowSize, Val: 6291456},
	{ID: http2.SettingMaxHeaderListSize, Val: 262144},
}

var chromeHeaderOrder = []string{
	"host",
	"content-length",
	"pragma",
	"cache-control",
	"sec-ch-ua",
	"sec-ch-ua-mobile",
	"sec-ch-ua-platform",
	"upgrade-insecure-requests",
	"origin",
	"content-type",
	"authorization",
	"user-agent",
	"accept",
	"x-original-referer",
	"x-reddit-client-version",
	"sec-fetch-site",
	"sec-fetch-mode",
	"sec-fetch-user",
	"sec-fetch-dest",
	"referer",
	"accept-encoding",
	"accept-language",
	"cookie",
	"priority",
}

var zstdDecoderPool = sync.Pool{
	New: func() any {
		d, err := newZstdDecoder(nil)
		if err != nil {
			return nil
		}
		return d
	},
}

func newZstdDecoder(r io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(
		r,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxWindow(maxZstdWindowBytes),
		zstd.WithDecoderMaxMemory(maxZstdWindowBytes),
	)
}

type Transport struct {
	next               http.RoundTripper
	skipAcceptEncoding bool
}

func NewTransport() *Transport {
	return NewTransportWithSettings(nil)
}

func NewTransportWithSettings(settings *exhttp.ClientSettings) *Transport {
	c := req.C().
		SetCommonHeaderOrder(chromeHeaderOrder...).
		ImpersonateChrome().
		SetTLSFingerprint(utls.HelloChrome_155).
		DisableHTTP3().
		DisableAutoDecode().
		SetHTTP2SettingsFrame(chromeHTTP2Settings...)
	if settings != nil {
		s := *settings
		s.ResponseHeaderTimeout = 0
		s.DisableHTTP2 = false
		return &Transport{next: req.MakeTransportOverride(c)(s)}
	}
	return &Transport{next: c.GetTransport()}
}

func WrapTransport(base http.RoundTripper) *Transport {
	if base == nil {
		return NewTransport()
	}
	return &Transport{next: base, skipAcceptEncoding: true}
}

func IsClientHTTPError(err error) bool {
	return err != nil && strings.Contains(err.Error(), clientHTTPErrorPrefix)
}

func (t *Transport) CloseIdleConnections() {
	if t == nil || t.next == nil {
		return
	}
	if closer, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	ua := r.Header.Get("User-Agent")
	if ua == "" {
		ua = DefaultRedditUserAgent
		r.Header.Set("User-Agent", ua)
	}
	if ua == DefaultRedditUserAgent {
		if r.Header.Get("Sec-Ch-Ua") == "" {
			r.Header.Set("Sec-Ch-Ua", chromeClientHintUA)
		}
		if r.Header.Get("Sec-Ch-Ua-Mobile") == "" {
			r.Header.Set("Sec-Ch-Ua-Mobile", "?0")
		}
		if r.Header.Get("Sec-Ch-Ua-Platform") == "" {
			r.Header.Set("Sec-Ch-Ua-Platform", chromeClientHintPlatform)
		}
	}
	if r.Header.Get("Accept-Language") == "" {
		r.Header.Set("Accept-Language", chromeAcceptLanguage)
	}
	addedAcceptEncoding := false
	if !t.skipAcceptEncoding && r.Header.Get("Accept-Encoding") == "" && r.Method != http.MethodHead && r.Header.Get("Range") == "" {
		r.Header.Set("Accept-Encoding", chromeAcceptEncoding)
		addedAcceptEncoding = true
	}
	resp, err := t.next.RoundTrip(r)
	if err != nil || resp == nil || !addedAcceptEncoding || resp.Body == nil ||
		resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		return resp, err
	}
	if err = decompressResponse(resp); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func (t *Transport) forHomeserver(host string) http.RoundTripper {
	return homeserverTransport{base: t, host: host}
}

type homeserverTransport struct {
	base *Transport
	host string
}

func (t homeserverTransport) CloseIdleConnections() {
	t.base.CloseIdleConnections()
}

func (t homeserverTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if t.host != "" && strings.EqualFold(r.URL.Host, t.host) {
		if r.Header.Get("Accept") == "" {
			r.Header.Set("Accept", "*/*")
		}
		if r.Header.Get("Origin") == "" {
			r.Header.Set("Origin", DefaultRedditURL)
		}
		if r.Header.Get("Referer") == "" {
			r.Header.Set("Referer", DefaultRedditURL+"/")
		}
		if r.Header.Get("Sec-Fetch-Site") == "" {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		if r.Header.Get("Sec-Fetch-Mode") == "" {
			r.Header.Set("Sec-Fetch-Mode", "cors")
		}
		if r.Header.Get("Sec-Fetch-Dest") == "" {
			r.Header.Set("Sec-Fetch-Dest", "empty")
		}
		if r.Header.Get("Priority") == "" {
			r.Header.Set("Priority", chromeFetchPriority)
		}
	} else {
		r.Header.Set("Referer", DefaultRedditURL+"/")
		SetImageHeaders(r)
	}
	return t.base.RoundTrip(r)
}

func SetImageHeaders(r *http.Request) {
	if r.Header.Get("Accept") == "" {
		r.Header.Set("Accept", chromeImageAccept)
	}
	if r.Header.Get("Referer") == "" {
		r.Header.Set("Referer", DefaultRedditURL+"/")
	}
	if r.Header.Get("Sec-Fetch-Site") == "" {
		r.Header.Set("Sec-Fetch-Site", "cross-site")
	}
	if r.Header.Get("Sec-Fetch-Mode") == "" {
		r.Header.Set("Sec-Fetch-Mode", "no-cors")
	}
	if r.Header.Get("Sec-Fetch-Dest") == "" {
		r.Header.Set("Sec-Fetch-Dest", "image")
	}
}

func NewHTTPClient(jar http.CookieJar, timeout time.Duration, transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = NewTransport()
	}
	return &http.Client{Jar: jar, Timeout: timeout, Transport: transport}
}

func readResponseBounded(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("reddit http: response body exceeded %d bytes", limit)
	}
	return body, nil
}

func parseContentEncodings(values []string) []string {
	var encodings []string
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			enc := strings.TrimSpace(strings.ToLower(part))
			if enc == "" || enc == "identity" {
				continue
			}
			encodings = append(encodings, enc)
		}
	}
	return encodings
}

func decompressResponse(resp *http.Response) error {
	encodings := parseContentEncodings(resp.Header.Values("Content-Encoding"))
	if len(encodings) == 0 {
		return nil
	}
	for _, enc := range encodings {
		switch enc {
		case "gzip", "x-gzip", "deflate", "br", "zstd":
		default:
			return fmt.Errorf("reddit http: unsupported content-encoding %q", enc)
		}
	}
	body := resp.Body
	for i := len(encodings) - 1; i >= 0; i-- {
		body = &decodedReadCloser{raw: body, encoding: encodings[i]}
	}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	resp.Body = body
	return nil
}

type decodedReadCloser struct {
	mu       sync.Mutex
	raw      io.ReadCloser
	encoding string
	reader   io.Reader
	closer   func() error
	err      error
	closed   atomic.Bool
}

func (d *decodedReadCloser) Read(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if d.err != nil {
		return 0, d.err
	}
	if d.reader == nil {
		br := bufio.NewReader(d.raw)
		if _, err := br.Peek(1); err != nil {
			d.err = err
			return 0, err
		}
		if err := d.initReader(br); err != nil {
			d.err = err
			return 0, err
		}
	}
	return d.reader.Read(p)
}

func (d *decodedReadCloser) initReader(br *bufio.Reader) error {
	switch d.encoding {
	case "gzip", "x-gzip":
		gr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		d.reader = gr
		d.closer = gr.Close
	case "deflate":
		if peek, err := br.Peek(2); err == nil && isZlibHeader(peek[0], peek[1]) {
			zr, err := zlib.NewReader(br)
			if err != nil {
				return err
			}
			d.reader = zr
			d.closer = zr.Close
			return nil
		}
		fr := flate.NewReader(br)
		d.reader = fr
		d.closer = fr.Close
	case "br":
		d.reader = brotli.NewReader(br)
	case "zstd":
		var zr *zstd.Decoder
		if pooled := zstdDecoderPool.Get(); pooled != nil {
			zr = pooled.(*zstd.Decoder)
		}
		var err error
		if zr == nil {
			zr, err = newZstdDecoder(br)
		} else {
			err = zr.Reset(br)
		}
		if err != nil {
			if zr != nil {
				releaseZstdDecoder(zr)
			}
			return err
		}
		d.reader = zr
		d.closer = func() error {
			releaseZstdDecoder(zr)
			return nil
		}
	}
	return nil
}

func releaseZstdDecoder(zr *zstd.Decoder) {
	if zr.Reset(nil) == nil {
		zstdDecoderPool.Put(zr)
		return
	}
	zr.Close()
}

func (d *decodedReadCloser) Close() error {
	if d.closed.Swap(true) {
		return nil
	}
	rawErr := d.raw.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	var closeErr error
	if d.closer != nil {
		closeErr = d.closer()
		d.closer = nil
	}
	d.reader = nil
	if closeErr != nil {
		return closeErr
	}
	return rawErr
}

func isZlibHeader(cmf, flg byte) bool {
	return cmf&0x0f == 8 && cmf>>4 <= 7 && flg&0x20 == 0 && (int(cmf)<<8|int(flg))%31 == 0
}
