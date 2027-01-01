package connector

import (
	"context"
	"errors"
	"net/http"

	"github.com/rs/zerolog"
	"go.mau.fi/util/shape"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/event"

	"github.com/beeper/reddit/pkg/redditchat"
)

type redditFailure int

const (
	redditFailureTransient redditFailure = iota
	redditFailureRateLimited
	redditFailureUnauthorized
	redditFailureForbidden
	redditFailureRejected
)

func classifyRedditError(err error) redditFailure {
	redditErr, ok := redditchat.ExtractRedditError(err)
	switch {
	case ok && (redditErr.StatusCode == http.StatusTooManyRequests || redditErr.ErrCode == mautrix.MLimitExceeded.ErrCode):
		return redditFailureRateLimited
	case isUnauthorized(err):
		return redditFailureUnauthorized
	case ok && redditErr.StatusCode == http.StatusForbidden:
		return redditFailureForbidden
	case isPermanentHTTPError(err):
		return redditFailureRejected
	default:
		return redditFailureTransient
	}
}

// wrapRedditError maps a failed Reddit request to a message status without
// exposing provider error text.
func wrapRedditError(err error) error {
	if err == nil {
		return nil
	}
	status := bridgev2.WrapErrorInStatus(err)
	if isUnbridgeable(err) {
		return status.WithIsCertain(true).WithErrorReason(event.MessageStatusUnsupported).WithStatus(event.MessageStatusFail).WithMessage("reddit chat details are unavailable")
	}
	switch classifyRedditError(err) {
	case redditFailureRateLimited:
		return status.WithIsCertain(true).WithErrorReason(event.MessageStatusNetworkError).WithMessage("reddit is rate limiting requests, try again later")
	case redditFailureUnauthorized:
		return status.WithIsCertain(true).WithErrorReason(event.MessageStatusNetworkError).WithMessage("reddit session expired")
	case redditFailureForbidden:
		return status.WithIsCertain(true).WithErrorReason(event.MessageStatusNoPermission).WithStatus(event.MessageStatusFail).WithMessage("reddit doesn't allow this")
	case redditFailureRejected:
		return status.WithIsCertain(true).WithErrorReason(event.MessageStatusGenericError).WithStatus(event.MessageStatusFail).WithMessage("reddit rejected this request")
	default:
		return status.WithIsCertain(false).WithErrorReason(event.MessageStatusNetworkError).WithMessage("couldn't reach reddit")
	}
}

func permanentFailure(reason event.MessageStatusReason, msg string) error {
	return bridgev2.WrapErrorInStatus(errors.New(msg)).WithIsCertain(true).WithErrorReason(reason).WithStatus(event.MessageStatusFail).WithMessage(msg)
}

func hasExtraErrorKeys(extra map[string]any) bool {
	for k := range extra {
		if k != "errcode" && k != "error" {
			return true
		}
	}
	return false
}

func withHTTPErrorShape(evt *zerolog.Event, err error) *zerolog.Event {
	var httpErr mautrix.HTTPError
	if !errors.As(err, &httpErr) {
		return evt
	}
	if bodyShape := shape.JSON([]byte(httpErr.ResponseBody), 3); len(bodyShape) > 0 {
		if httpErr.Request != nil && httpErr.Request.URL != nil {
			reqURL := httpErr.Request.URL.String()
			evt = evt.Str("url_shape", shape.URL(reqURL))
		}
		return evt.Strs("response_shape", bodyShape)
	}
	if httpErr.RespError != nil && hasExtraErrorKeys(httpErr.RespError.ExtraData) {
		if httpErr.Request != nil && httpErr.Request.URL != nil {
			reqURL := httpErr.Request.URL.String()
			evt = evt.Str("url_shape", shape.URL(reqURL))
		}
		return evt.Strs("error_keys", shape.Keys(httpErr.RespError.ExtraData))
	}
	return evt
}

func withWireErrorShape(evt *zerolog.Event, err error) *zerolog.Event {
	if field, s := redditchat.ErrorShape(err); len(s) > 0 {
		return evt.Strs(field, s)
	}
	return evt
}

// wrapRedditRespError maps a failed Reddit request to a provisioning error. The
// original error is logged and kept as the internal error.
func wrapRedditRespError(ctx context.Context, err error) error {
	withHTTPErrorShape(zerolog.Ctx(ctx).Err(err), err).Msg("Reddit request failed")
	var mapped bridgev2.RespError
	switch classifyRedditError(err) {
	case redditFailureRateLimited:
		mapped = bridgev2.RespError(mautrix.MLimitExceeded.WithMessage("Reddit is rate limiting requests. Please try again later.").WithStatus(http.StatusBadRequest))
	case redditFailureUnauthorized:
		mapped = bridgev2.RespError(mautrix.MUnknown.WithMessage("Reddit session expired. Please try again shortly."))
	case redditFailureForbidden:
		mapped = bridgev2.RespError(mautrix.MForbidden.WithMessage("Reddit doesn't allow this request."))
	case redditFailureRejected:
		mapped = bridgev2.RespError(mautrix.MUnknown.WithMessage("Reddit rejected the request.").WithStatus(http.StatusBadRequest))
	default:
		mapped = bridgev2.RespError(mautrix.MUnknown.WithMessage("Failed to reach Reddit. Please try again."))
	}
	return mapped.WithInternalError(err)
}
