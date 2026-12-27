package connector

import (
	"errors"
	"fmt"
	"net/http"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"

	"github.com/beeper/reddit/pkg/redditchat"
)

var (
	ErrLoginMissingCredentials = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.MISSING_CREDENTIALS",
		Err:            "Username and password are required.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginMissingOTP = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.MISSING_OTP",
		Err:            "Enter the 6-digit code from your authenticator app.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginVerificationFailed = bridgev2.RespError{
		ErrCode:    "FI.MAU.REDDIT.VERIFICATION_FAILED",
		Err:        "Reddit verification did not complete. Please try again.",
		StatusCode: http.StatusBadRequest,
	}
	ErrLoginInvalidCredentials = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.INVALID_CREDENTIALS",
		Err:            "Reddit rejected that username or password. Please check them and try again.",
		StatusCode:     http.StatusUnauthorized,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginInvalidOTP = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.INVALID_OTP",
		Err:            "That two-factor code wasn't accepted. Please try again.",
		StatusCode:     http.StatusUnauthorized,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginSSORequired = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.SSO_REQUIRED",
		Err:            "This Reddit account signs in with Google or Apple, which this bridge can't use. Set a Reddit password on reddit.com, then try again.",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUnsupported,
	}
	ErrLoginVerificationBlocked = bridgev2.RespError{
		ErrCode:        "FI.MAU.REDDIT.VERIFICATION_BLOCKED",
		Err:            "Reddit blocked the sign-in with a verification check. Please wait a few minutes and try again.",
		StatusCode:     http.StatusForbidden,
		LoginErrorKind: mautrix.LoginErrorKindRemoteLimit,
	}
	ErrLoginClientHTTPFailed = bridgev2.RespError{
		ErrCode:    "FI.MAU.REDDIT.CLIENT_HTTP_FAILED",
		Err:        "The request did not complete on this device. Check your internet connection, VPN or content filter and try again.",
		StatusCode: http.StatusBadRequest,
	}
	ErrLoginRejected = bridgev2.RespError{
		ErrCode:    "FI.MAU.REDDIT.LOGIN_REJECTED",
		StatusCode: http.StatusBadRequest,
	}
	ErrLoginUnknown = bridgev2.RespError(mautrix.MUnknown.WithMessage("Internal error logging in to Reddit"))
)

// The original error stays in the chain for logs; only the mapped RespError is
// written to the client.
func wrapRedditLoginError(err error) error {
	var mapped bridgev2.RespError
	var statusErr *redditchat.LoginHTTPError
	switch {
	case errors.Is(err, redditchat.ErrInvalidCredentials):
		mapped = ErrLoginInvalidCredentials
	case errors.Is(err, redditchat.ErrInvalidOTP):
		mapped = ErrLoginInvalidOTP
	case errors.Is(err, redditchat.ErrSSORequired):
		mapped = ErrLoginSSORequired
	case errors.Is(err, redditchat.ErrBrowserVerificationBlocked):
		mapped = ErrLoginVerificationBlocked
	case redditchat.IsClientHTTPError(err):
		mapped = ErrLoginClientHTTPFailed
	case errors.As(err, &statusErr):
		mapped = ErrLoginRejected.WithMessage("Reddit rejected the %s request (HTTP %d).", statusErr.Operation, statusErr.StatusCode)
		if statusErr.StatusCode == http.StatusTooManyRequests {
			mapped = mapped.WithLoginErrorKind(mautrix.LoginErrorKindRemoteLimit)
		}
	default:
		mapped = ErrLoginUnknown
	}
	return fmt.Errorf("%w: %w", mapped, err)
}
