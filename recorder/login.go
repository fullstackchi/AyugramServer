package recorder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"ayugram-server/store"
)

// Terminal talks to the person who logs in.
type Terminal struct {
	Say func(text string)
	// Ask returns one line. A secret one must not be shown while typing.
	Ask func(ctx context.Context, question string, secret bool) (string, error)
}

type LoginOptions struct {
	APIID    int
	APIHash  string
	Version  string
	Telegram telegram.Options // as in Service
}

// maxWrong stops before Telegram does. Too many wrong codes or passwords block
// the number for a day.
const maxWrong = 4

// Login adds an account, or renews the login of a known one. The login belongs
// to this process until it is stored, and nobody else may use it before. The
// text of an error is meant for the user.
func Login(ctx context.Context, s *store.Store, o LoginOptions, ui Terminal) (account int64, err error) {
	data := &session.StorageMemory{}
	careful := &loginCalls{}
	options := o.Telegram
	options.SessionStorage = data
	options.NoUpdates = true
	options.Device = device(o.Version)
	options.Middlewares = []telegram.Middleware{only(signingIn), careful}
	// Ctrl+C stops the steps, but not the connection: it is still needed to end
	// a login that will not be stored.
	connection, disconnect := context.WithCancel(context.WithoutCancel(ctx))
	defer disconnect()
	var refused atomic.Pointer[error] // the setup of the connection
	refuse := func(_ bool, wait time.Duration) {
		err := floodWait(wait)
		refused.Store(&err)
		disconnect()
	}
	options.Logger = setupLog{refuse}
	options.ReconnectionBackoff = newReconnection
	options.OnConnDead = func(e telegram.ConnDeadEvent) {
		if e.Kind == telegram.ConnKindPrimary {
			careful.broken()
		}
		tooMany(refuse)(e)
	}
	client := telegram.NewClient(o.APIID, o.APIHash, options)
	connecting := context.AfterFunc(ctx, disconnect)
	var reason error // without the words that gotd puts around it
	err = client.Run(connection, func(connected context.Context) (err error) {
		defer func() { reason = err }()
		if !connecting() {
			return ctx.Err()
		}
		steps, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(connected, stop)()

		self, err := signIn(steps, client.Auth(), ui)
		// From here on, Telegram may list a new device. It is either stored or
		// logged out again.
		if err != nil {
			if careful.unsure.Load() {
				err = endLogin(connected, client, err)
			}
			return err
		}
		if err := keepLogin(connected, s, o, self, data); err != nil {
			return endLogin(connected, client, err)
		}
		account = self.ID
		return nil
	})
	switch {
	case account != 0: // stored, whatever happened to the connection later
		return account, nil
	case err == nil: // gotd reports no error when it was stopped
		err = errors.Join(ctx.Err(), errors.New("the login was stopped"))
	}
	if e := refused.Load(); e != nil {
		err = *e
	}
	if reason != nil {
		err = reason
	}
	return 0, explain(err)
}

func endLogin(ctx context.Context, client *telegram.Client, reason error) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := client.LogOut(ctx); err != nil {
		return fmt.Errorf("%w. Ending the new login failed too (%v). Please look in Telegram, Settings, Devices, and end the session \"ayugram-server\" there", explain(reason), err)
	}
	return reason
}

// loginCalls limits the time of each call. The calls that create a login are
// not stopped by Ctrl+C, because then nobody would know if it exists.
//
// gotd sends a request again when the connection breaks before the answer. For
// most steps of a login that is wrong: Telegram may have received the first
// one, and too many codes or tries block the number. So these steps end with
// an error instead.
type loginCalls struct {
	unsure atomic.Bool // a call that creates a login got no answer

	mu   sync.Mutex
	stop context.CancelCauseFunc // ends the running call that must not be repeated
}

var errNoAnswer = errors.New("the connection to Telegram broke before the answer came. The last step may have worked or not, and it was not repeated. Please wait a few minutes, and then start the login again")

func (l *loginCalls) broken() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stop != nil {
		l.stop(errNoAnswer)
	}
}

func (l *loginCalls) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		method := telegram.MethodName(input)
		creates := method == "auth.signIn" || method == "auth.checkPassword"
		if creates {
			if err := ctx.Err(); err != nil {
				return err
			}
			ctx = context.WithoutCancel(ctx)
		}
		ctx, cancel := context.WithTimeoutCause(ctx, time.Minute, errNoAnswer)
		defer cancel()
		switch method {
		case "users.getUsers", "account.getPassword", "auth.logOut": // these may be repeated
		default:
			var stop context.CancelCauseFunc
			ctx, stop = context.WithCancelCause(ctx)
			l.mu.Lock()
			l.stop = stop
			l.mu.Unlock()
			defer func() {
				l.mu.Lock()
				l.stop = nil
				l.mu.Unlock()
				stop(nil)
			}()
		}
		err := next.Invoke(ctx, input, output)
		_, answered := tgerr.As(err)
		if creates {
			l.unsure.Store(err != nil && !answered)
		}
		if err != nil && !answered && context.Cause(ctx) == errNoAnswer {
			return errNoAnswer
		}
		return err
	}
}

func keepLogin(ctx context.Context, s *store.Store, o LoginOptions, self *tg.User, data *session.StorageMemory) error {
	raw, err := data.LoadSession(ctx)
	// gotd stores it a moment after it reports that the connection is ready.
	for end := time.Now().Add(5 * time.Second); errors.Is(err, session.ErrNotFound) && time.Now().Before(end) && sleep(ctx, 50*time.Millisecond) == nil; {
		raw, err = data.LoadSession(ctx)
	}
	if err != nil {
		return fmt.Errorf("the login data is missing: %w", err)
	}
	err = s.Update(ctx, func(t *store.Tx) error {
		return errors.Join(
			t.PutAccount(self.ID, userName(self), store.StateConnecting),
			t.PutSession(store.Session{Account: self.ID, APIID: o.APIID, APIHash: o.APIHash, Data: raw}))
	})
	if errors.Is(err, store.ErrConnected) {
		return fmt.Errorf("%w. The new login was ended again, the old one stays", err)
	}
	if err != nil {
		return fmt.Errorf("the login could not be stored: %w", err)
	}
	return nil
}

// signIn walks through all steps that Telegram may ask for. It sends a request
// only for something that the user entered, and never repeats one by itself
// after a waiting time or a wrong input.
func signIn(ctx context.Context, c *auth.Client, ui Terminal) (*tg.User, error) {
	var phone string
	var s *auth.Session
	var state auth.State
	var err error
	for try := 1; ; try++ {
		if phone, err = askPhone(ctx, ui); err != nil {
			return nil, err
		}
		s = auth.NewSession(c, phone, auth.SessionOptions{})
		if state, err = s.Start(ctx); err == nil {
			break
		}
		if !tgerr.Is(err, "PHONE_NUMBER_INVALID") || try == maxWrong {
			return nil, err
		}
		ui.Say("Telegram does not know this number format. Check the country code.")
	}

	var told auth.State // the state that was already described
	wrong, renewed := 0, 0
	again := func(text string) error { // after a wrong input
		if wrong++; wrong >= maxWrong {
			return errors.New("too many wrong tries. Please wait a while and check the input before you start again")
		}
		ui.Say(text)
		return nil
	}
	for {
		next := state
		switch st := state.(type) {
		case auth.Ready:
			self, ok := st.Authorization.User.(*tg.User)
			if !ok {
				return nil, errors.New("Telegram did not say which account this is")
			}
			return self, nil

		case auth.WaitCode:
			if _, ok := st.Type.(*tg.AuthSentCodeTypeFirebaseSMS); ok {
				// Only official apps can receive this one.
				if st.NextType == nil {
					return nil, errors.New("Telegram would send the code only to an official app. Log in to Telegram on a phone or computer first, and then try again: the code will arrive there")
				}
				ui.Say("Telegram offered a method that only official apps can use. Asking for another one.")
				if err := sleep(ctx, time.Until(st.ResendAfter)); err != nil {
					return nil, err
				}
				if next, err = s.Resend(ctx, ""); err != nil {
					return nil, err
				}
				break
			}
			how, length, digits := codeKind(st.Type)
			if told != state {
				ui.Say(how + "\nNever send this code to anybody. Do not send it to yourself in Telegram either: it would stop working at once.")
			}
			told = state
			question := "Code"
			if st.NextType != nil {
				question = `Code, or "resend" if it did not arrive`
			}
			code, err := ui.Ask(ctx, question, false)
			if err != nil {
				return nil, err
			}
			if code = strings.TrimSpace(code); strings.EqualFold(code, "resend") {
				next, err = s.Resend(ctx, "")
				switch {
				case errors.Is(err, auth.ErrCannotResend) && st.NextType != nil:
					ui.Say(fmt.Sprintf("A new code can be sent in %s.", waitText(time.Until(st.ResendAfter))))
				case errors.Is(err, auth.ErrCannotResend), tgerr.Is(err, "SEND_CODE_UNAVAILABLE"):
					ui.Say("Telegram has no other way to send the code. Please look again in all your Telegram apps, or try later.")
				case err != nil:
					return nil, err
				}
				break
			}
			if digits {
				code = strings.Map(func(r rune) rune {
					if unicode.IsSpace(r) || r == '-' {
						return -1
					}
					return r
				}, code)
				if !onlyDigits(code) || length > 0 && len(code) != length {
					if length > 0 {
						ui.Say(fmt.Sprintf("The code has %d digits.", length))
					} else {
						ui.Say("The code has only digits.")
					}
					break // nothing was sent
				}
			}
			if code == "" {
				break
			}
			next, err = s.Code(ctx, code)
			switch {
			case tgerr.Is(err, "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY"):
				if err := again("This code is wrong. Please try again. No new code was sent."); err != nil {
					return nil, err
				}
			case tgerr.Is(err, "PHONE_CODE_EXPIRED", "PHONE_CODE_HASH_EMPTY"):
				if renewed++; renewed > 2 {
					return nil, errors.New("the codes expired several times. Please try again later")
				}
				if _, err := ui.Ask(ctx, "The code has expired. Press Enter to get a new one", false); err != nil {
					return nil, err
				}
				s = auth.NewSession(c, phone, auth.SessionOptions{})
				if next, err = s.Start(ctx); err != nil {
					return nil, err
				}
				told = nil
			case err != nil:
				return nil, err
			}

		case auth.WaitEmailAddress:
			if told != state {
				ui.Say("Telegram wants an email address for this account before it sends a login code. This changes your account: later logins may use this address.")
			}
			told = state
			email, err := ui.Ask(ctx, "Email address", false)
			if err != nil {
				return nil, err
			}
			if email = strings.TrimSpace(email); !strings.Contains(email, "@") {
				break
			}
			next, err = s.SetEmail(ctx, email)
			if tgerr.Is(err, "EMAIL_INVALID", "EMAIL_NOT_ALLOWED") {
				if err := again("Telegram does not accept this address. Please enter another one."); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			}

		case auth.WaitEmailCode:
			if told != state {
				ui.Say(fmt.Sprintf("Telegram sent a code by email to %s.", st.Pattern))
				if !st.ResetPendingUntil.IsZero() {
					ui.Say(fmt.Sprintf("The email address will be removed from the account in %s. After that, start the login again.", waitText(time.Until(st.ResetPendingUntil))))
				}
			}
			told = state
			question := "Code from the email"
			canReset := !st.Setup && time.Now().After(st.ResetPendingUntil)
			if canReset {
				question += `, or "reset" if you cannot read these emails`
			}
			code, err := ui.Ask(ctx, question, false)
			if err != nil {
				return nil, err
			}
			if code = strings.TrimSpace(code); code == "" {
				break
			}
			if strings.EqualFold(code, "reset") && canReset {
				question := "This asks Telegram to remove the email address from your account."
				if !st.ResetAvailableAfter.IsZero() {
					question += fmt.Sprintf(" Telegram does it after %s.", waitText(time.Until(st.ResetAvailableAfter)))
				}
				sure, err := ui.Ask(ctx, question+` Type "yes" to do it`, false)
				if err != nil {
					return nil, err
				}
				if !strings.EqualFold(strings.TrimSpace(sure), "yes") {
					break
				}
				if next, err = s.ResetEmail(ctx); err != nil {
					return nil, err
				}
				break
			}
			next, err = s.EmailCode(ctx, code)
			switch {
			case tgerr.Is(err, "CODE_INVALID", "PHONE_CODE_INVALID", "EMAIL_VERIFY_EXPIRED", "EMAIL_CODE_INVALID"):
				if err := again("This code is wrong or too old. Please try again."); err != nil {
					return nil, err
				}
			case err != nil:
				return nil, err
			}

		case auth.WaitPassword:
			question := "Two-step verification password"
			if st.Hint != "" {
				question += " (hint: " + st.Hint + ")"
			}
			password, err := ui.Ask(ctx, question, true)
			if err != nil {
				return nil, err
			}
			if password == "" {
				break
			}
			hash := auth.PasswordHashFor([]byte(password))
			next, err = s.Password(ctx, hash)
			if tgerr.Is(err, "SRP_ID_INVALID") { // not a wrong password: its parameters were too old
				next, err = s.Password(ctx, hash)
			}
			if errors.Is(err, auth.ErrPasswordInvalid) || tgerr.Is(err, "PASSWORD_HASH_INVALID") {
				if err := again("This password is wrong. Please try again."); err != nil {
					return nil, err
				}
			} else if err != nil {
				return nil, err
			}

		case auth.WaitPayment:
			return nil, errors.New("Telegram asks for a payment before it sends a code to this number. This works only in the official app. Log in there first, and then try again: the code will arrive there")

		case auth.WaitRegistration:
			return nil, errNotRegistered

		default:
			return nil, fmt.Errorf("unknown step of the login: %T", state)
		}
		state = next
	}
}

var errNotRegistered = errors.New("no Telegram account has this number. This program never creates one")

func askPhone(ctx context.Context, ui Terminal) (string, error) {
	for {
		text, err := ui.Ask(ctx, "Phone number with country code, for example +1 202 555 0100", false)
		if err != nil {
			return "", err
		}
		phone := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || strings.ContainsRune("+-().", r) {
				return -1
			}
			return r
		}, text)
		if onlyDigits(phone) && len(phone) >= 7 && len(phone) <= 15 {
			return "+" + phone, nil
		}
		ui.Say("A number has 7 to 15 digits, including the country code.")
	}
}

func onlyDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// codeKind says where the code is, how long it is (0 if unknown), and whether
// it has only digits.
func codeKind(t tg.AuthSentCodeTypeClass) (how string, length int, digits bool) {
	begins := func(what, beginning string) string {
		if beginning != "" {
			return what + fmt.Sprintf(" It begins with %q.", beginning)
		}
		return what
	}
	switch t := t.(type) {
	case *tg.AuthSentCodeTypeApp:
		return "Open Telegram on your phone or computer. The code is in a message from \"Telegram\".", t.Length, true
	case *tg.AuthSentCodeTypeSMS:
		return "Telegram sent the code by SMS.", t.Length, true
	case *tg.AuthSentCodeTypeCall:
		return "Telegram will call you and say the code.", t.Length, true
	case *tg.AuthSentCodeTypeMissedCall:
		return fmt.Sprintf("Telegram will call you and hang up. The code is the last %d digits of the number that called. It begins with %s.", t.Length, t.Prefix), t.Length, true
	case *tg.AuthSentCodeTypeFlashCall:
		return fmt.Sprintf("Telegram will call you and hang up. The code is the number that called. It looks like %s.", t.Pattern), 0, true
	case *tg.AuthSentCodeTypeFragmentSMS:
		return "The code is on Fragment: " + t.URL, t.Length, true
	case *tg.AuthSentCodeTypeSMSWord:
		return begins("Telegram sent an SMS with a word.", t.Beginning), 0, false
	case *tg.AuthSentCodeTypeSMSPhrase:
		return begins("Telegram sent an SMS with a phrase.", t.Beginning), 0, false
	}
	return "Telegram sent a code.", 0, false
}

func waitText(d time.Duration) string {
	d = max(d, time.Second)
	switch {
	case d < 2*time.Minute:
		return fmt.Sprintf("%d seconds", int(d.Seconds()+0.5))
	case d < 2*time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()+0.99))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours", int(d.Hours()+0.99))
	}
	return fmt.Sprintf("%d days", int(d.Hours()/24+0.99))
}

// ErrAPI means that the API id and hash must be corrected.
var ErrAPI = errors.New("Telegram does not accept the API id and hash")

// explain turns Telegram's error codes into sentences.
func explain(err error) error {
	if d, ok := tgerr.AsFloodWait(err); ok {
		return fmt.Errorf("Telegram asks to wait %s before the next try. Trying earlier makes the wait longer", waitText(d))
	}
	if tgerr.Is(err, "API_ID_INVALID", "CONNECTION_API_ID_INVALID") {
		return fmt.Errorf("%w. Copy both again from https://my.telegram.org, \"API development tools\"", ErrAPI)
	}
	if tgerr.Is(err, "API_ID_PUBLISHED_FLOOD") {
		return fmt.Errorf("%w, because this API id is known to the public. Create your own at https://my.telegram.org, \"API development tools\"", ErrAPI)
	}
	for code, text := range map[string]string{
		"PHONE_NUMBER_FLOOD":                "too many codes were requested for this number. Please wait a day",
		"PHONE_PASSWORD_FLOOD":              "too many tries with this number. Please wait a day",
		"PHONE_NUMBER_BANNED":               "Telegram has banned this number",
		"USER_DEACTIVATED":                  "this account was deleted or banned",
		"USER_DEACTIVATED_BAN":              "Telegram has banned this account",
		"PHONE_NUMBER_UNOCCUPIED":           errNotRegistered.Error(),
		"PHONE_NUMBER_INVALID":              "Telegram does not accept this phone number",
		"PHONE_NUMBER_APP_SIGNUP_FORBIDDEN": errNotRegistered.Error(),
		"AUTH_RESTART":                      "Telegram asks to start the login again",
		"UPDATE_APP_TO_LOGIN":               "Telegram demands a newer version of this program",
	} {
		if tgerr.Is(err, code) {
			return errors.New(text)
		}
	}
	return err
}
