package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/id"

	"github.com/beeper/reddit/pkg/redditchat"
)

const (
	FlowIDPassword = "fi.mau.reddit.password"

	StepIDEnterCredentials = "fi.mau.reddit.enter_credentials"
	StepIDCaptchaPassword  = "fi.mau.reddit.captcha_password"
	StepIDEnterOTP         = "fi.mau.reddit.enter_otp"
	StepIDCaptchaOTP       = "fi.mau.reddit.captcha_otp"
	StepIDComplete         = "fi.mau.reddit.complete"

	FieldUsername       = "username"
	FieldPassword       = "password"
	FieldOTPCode        = "otp_code"
	FieldRecaptchaToken = "recaptcha_token"
	FieldClientVersion  = "client_version"
)

func (rc *RedditConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{
		{
			Name:        msgFlowPasswordName.Message(),
			Description: msgFlowPasswordDescription.Message(),
			ID:          FlowIDPassword,
		},
	}
}

func (rc *RedditConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != FlowIDPassword {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	loginCtx, cancel := context.WithCancel(context.Background())
	return &PasswordLogin{main: rc, user: user, ctx: loginCtx, cancel: cancel, step: StepIDEnterCredentials}, nil
}

// PasswordLogin maps Reddit's password, verification and OTP operations directly
// onto bridgev2 login steps. No native worker runs between steps.
type PasswordLogin struct {
	main                    *RedditConnector
	user                    *bridgev2.User
	ctx                     context.Context
	cancel                  context.CancelFunc
	step                    string
	httpTransport           bridgev2.FingerprintingRoundTripper
	localTransportMu        sync.Mutex
	localTransport          *redditchat.Transport
	session                 *redditchat.RedditSession
	username, password, otp string
}

var (
	_ bridgev2.LoginProcess             = (*PasswordLogin)(nil)
	_ bridgev2.LoginProcessWithOverride = (*PasswordLogin)(nil)
	_ bridgev2.LoginProcessWithParams   = (*PasswordLogin)(nil)
	_ bridgev2.LoginProcessUserInput    = (*PasswordLogin)(nil)
	_ bridgev2.LoginProcessCookies      = (*PasswordLogin)(nil)
)

func (p *PasswordLogin) Cancel() {
	p.cancel()
	p.closeLocalTransport()
}

func (p *PasswordLogin) closeLocalTransport() {
	p.localTransportMu.Lock()
	transport := p.localTransport
	p.localTransport = nil
	p.localTransportMu.Unlock()
	if transport != nil {
		transport.CloseIdleConnections()
	}
}

func (p *PasswordLogin) newLoginHTTPClient() (*http.Client, error) {
	jar, err := redditchat.NewCookieJar()
	if err != nil {
		return nil, err
	}
	if p.httpTransport != nil {
		return redditchat.NewHTTPClient(jar, 0, redditchat.WrapTransport(p.httpTransport)), nil
	}
	transport := redditchat.NewTransportWithSettings(p.main.httpClientSettings())
	p.localTransportMu.Lock()
	prev := p.localTransport
	p.localTransport = transport
	p.localTransportMu.Unlock()
	if prev != nil {
		prev.CloseIdleConnections()
	}
	return redditchat.NewHTTPClient(jar, 30*time.Second, transport), nil
}

func (p *PasswordLogin) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	return p.StartWithParams(ctx, bridgev2.LoginStartParams{Override: override})
}

func (p *PasswordLogin) StartWithParams(ctx context.Context, params bridgev2.LoginStartParams) (*bridgev2.LoginStep, error) {
	if params.HTTP != nil {
		params.HTTP.SetFingerprint("chrome")
		p.httpTransport = params.HTTP
	}
	return p.Start(ctx)
}

// Keep process cancellation effective even if it races with a provisioning
// worker starting a step. The supplied context also cancels that step's IO.
func (p *PasswordLogin) stepContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	if p.ctx.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (p *PasswordLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       StepIDEnterCredentials,
		Instructions: msgStepCredentialsInstructions.Message(),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           bridgev2.LoginInputFieldTypeUsername,
					ID:             FieldUsername,
					Name:           msgFieldUsernameName.Message(),
					AutofillDomain: "reddit.com",
				},
				{
					Type:           bridgev2.LoginInputFieldTypePassword,
					ID:             FieldPassword,
					Name:           msgFieldPasswordName.Message(),
					AutofillDomain: "reddit.com",
				},
			},
		},
	}, nil
}

func (p *PasswordLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	ctx, done := p.stepContext(ctx)
	defer done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch p.step {
	case StepIDEnterCredentials:
		p.username, p.password = strings.TrimSpace(input[FieldUsername]), input[FieldPassword]
		if p.username == "" || p.password == "" {
			return nil, ErrLoginMissingCredentials
		}
		httpClient, err := p.newLoginHTTPClient()
		if err == nil {
			p.session, err = redditchat.NewRedditSession(httpClient, "", "")
		}
		if err == nil {
			err = p.session.PrepareLogin(ctx, p.username)
		}
		if err != nil {
			return nil, wrapRedditLoginError(err)
		}
		return p.buildCaptchaStep(p.session.CaptchaRequest(redditchat.CaptchaStepPassword)), nil
	case StepIDEnterOTP:
		p.otp = strings.TrimSpace(input[FieldOTPCode])
		if len(p.otp) != 6 || strings.Trim(p.otp, "0123456789") != "" {
			return nil, ErrLoginMissingOTP
		}
		return p.buildCaptchaStep(p.session.CaptchaRequest(redditchat.CaptchaStepOTP)), nil
	default:
		return nil, bridgev2.RespError(mautrix.MBadState.WithMessage("Reddit login is not waiting for input.").WithStatus(http.StatusBadRequest)).WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
}

func (p *PasswordLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	ctx, done := p.stepContext(ctx)
	defer done()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.step != StepIDCaptchaPassword && p.step != StepIDCaptchaOTP {
		return nil, bridgev2.RespError(mautrix.MBadState.WithMessage("Reddit login is not waiting for verification.").WithStatus(http.StatusBadRequest)).WithLoginErrorKind(mautrix.LoginErrorKindInternal)
	}
	captcha := redditchat.CaptchaResult{
		Token:         strings.TrimSpace(cookies[FieldRecaptchaToken]),
		ClientVersion: strings.TrimSpace(cookies[FieldClientVersion]),
	}
	if captcha.Token == "" {
		return nil, ErrLoginVerificationFailed
	}
	var err error
	if p.step == StepIDCaptchaPassword {
		var needsOTP bool
		needsOTP, err = p.session.SubmitPassword(ctx, p.username, p.password, captcha)
		if err == nil && needsOTP {
			return p.buildOTPStep(), nil
		}
	} else {
		err = p.session.SubmitOTP(ctx, p.username, p.password, p.otp, captcha)
	}
	if err != nil {
		return nil, wrapRedditLoginError(err)
	}
	return p.completeStep(ctx)
}

func (p *PasswordLogin) buildCaptchaStep(req redditchat.CaptchaRequest) *bridgev2.LoginStep {
	stepID := StepIDCaptchaPassword
	if req.Step == redditchat.CaptchaStepOTP {
		stepID = StepIDCaptchaOTP
	}
	p.step = stepID
	// Wrap the redditchat-provided JS so the Promise it returns resolves to
	// {recaptcha_token: "..."} — the shape expected by LoginCookiesParams.
	js := fmt.Sprintf(`(async () => { const token = await %s; return { %q: token }; })()`,
		req.EnterpriseExecuteJavaScript(), FieldRecaptchaToken)
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       stepID,
		Instructions: msgStepCaptchaInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:       req.PageURL,
			UserAgent: redditchat.DefaultRedditUserAgent,
			Hidden:    true,
			Fields: []bridgev2.LoginCookieField{
				{
					ID:       FieldRecaptchaToken,
					Required: true,
					Sources: []bridgev2.LoginCookieFieldSource{
						{Type: bridgev2.LoginCookieTypeSpecial, Name: "recaptcha"},
					},
				},
				{
					// Sniff the real X-Reddit-Client-Version off the shreddit
					// page's own /svc/ requests. Optional: when the client can't
					// capture it, redditchat uses its default client version.
					ID:       FieldClientVersion,
					Required: false,
					Sources: []bridgev2.LoginCookieFieldSource{
						{
							Type:            bridgev2.LoginCookieTypeRequestHeader,
							Name:            "X-Reddit-Client-Version",
							RequestURLRegex: `https://www\.reddit\.com/svc/`,
						},
					},
				},
			},
			ExtractJS: js,
		},
	}
}

func (p *PasswordLogin) buildOTPStep() *bridgev2.LoginStep {
	p.step = StepIDEnterOTP
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       StepIDEnterOTP,
		Instructions: msgStepOTPInstructions.Message(),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type:           bridgev2.LoginInputFieldType2FACode,
					ID:             FieldOTPCode,
					Name:           msgFieldOTPName.Message(),
					Pattern:        `^[0-9]{6}$`,
					AutofillDomain: "reddit.com",
				},
			},
		},
	}
}

func (p *PasswordLogin) completeStep(ctx context.Context) (*bridgev2.LoginStep, error) {
	if err := p.ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		p.password, p.otp = "", ""
		p.closeLocalTransport()
	}()
	token, creds, err := redditchat.CredentialsFromRedditSession(ctx, p.session)
	if err != nil {
		return nil, wrapRedditLoginError(err)
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	cookiesJSON, err := serializeCookies(p.session)
	if err != nil {
		return nil, fmt.Errorf("serialize cookies: %w", err)
	}
	meta := &UserLoginMetadata{
		Credentials:     creds,
		CookiesJSON:     cookiesJSON,
		ClientVersion:   p.session.ClientVersion,
		ChatTokenExpiry: token.Expires,
		Username:        p.username,
	}
	loginID := makeUserLoginID(id.UserID(creds.UserID))
	remoteName := p.username
	ul, err := p.user.NewLogin(ctx, &database.UserLogin{
		ID:         loginID,
		Metadata:   meta,
		RemoteName: remoteName,
		RemoteProfile: status.RemoteProfile{
			Name: remoteName,
		},
	}, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, fmt.Errorf("save user login: %w", err)
	}
	p.step = StepIDComplete
	go ul.Client.Connect(ul.Log.WithContext(context.Background()))
	return &bridgev2.LoginStep{
		Type:           bridgev2.LoginStepTypeComplete,
		StepID:         StepIDComplete,
		Instructions:   msgStepCompleteInstructions.Render(l10n.Params{"username": remoteName}),
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: ul.ID, UserLogin: ul},
	}, nil
}

func serializeCookies(session *redditchat.RedditSession) (string, error) {
	if session == nil || session.Client == nil || session.Client.Jar == nil {
		return "", nil
	}
	u, err := url.Parse(session.BaseURL)
	if err != nil {
		return "", err
	}
	var httpCookies []*http.Cookie
	if jar, ok := session.Client.Jar.(*redditchat.CookieJar); ok {
		httpCookies = jar.Snapshot(u)
	} else {
		cookies := session.Client.Jar.Cookies(u)
		httpCookies = make([]*http.Cookie, 0, len(cookies))
		for _, c := range cookies {
			httpCookies = append(httpCookies, &http.Cookie{
				Name:  c.Name,
				Value: c.Value,
			})
		}
	}
	if len(httpCookies) == 0 {
		return "", nil
	}
	b, err := json.Marshal(httpCookies)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
