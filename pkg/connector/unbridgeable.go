package connector

import (
	"errors"
	"net/http"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
)

// unbridgeableError marks native data that can never be bridged, so skipping it
// is safe. Any other failure, such as a network error, must be retried.
type unbridgeableError struct {
	error
	log func(*zerolog.Event)
}

func (e unbridgeableError) Unwrap() error { return e.error }

func unbridgeable(err error) error {
	if err == nil {
		return nil
	}
	if errors.As(err, new(unbridgeableError)) {
		return err
	}
	return unbridgeableError{error: err}
}

func unbridgeableWith(err error, log func(*zerolog.Event)) error {
	if err == nil {
		return nil
	}
	if log == nil {
		return unbridgeable(err)
	}
	return unbridgeableError{error: err, log: log}
}

func applyUnbridgeableFields(evt *zerolog.Event, err error) *zerolog.Event {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if u, ok := cur.(unbridgeableError); ok && u.log != nil {
			u.log(evt)
		}
	}
	return evt
}

func isUnbridgeable(err error) bool {
	return errors.As(err, new(unbridgeableError)) ||
		errors.Is(err, bridgev2.ErrUnsupportedMessageType) ||
		errors.Is(err, bridgev2.ErrUnsupportedMediaType) ||
		errors.Is(err, bridgev2.ErrMediaTooLarge)
}

// The server refused this specific request, so repeating it cannot succeed.
// Beyond not-found, require a Matrix errcode: Reddit's edge also returns
// temporary HTML blocks. Expired sessions, timeouts and rate limits retry.
func isPermanentHTTPError(err error) bool {
	var httpErr mautrix.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Response == nil || isUnauthorized(err) {
		return false
	}
	code := httpErr.Response.StatusCode
	if isGoneStatus(code) {
		return true
	}
	return httpErr.RespError != nil && code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

func isGoneStatus(code int) bool {
	return code == http.StatusNotFound || code == http.StatusGone
}
