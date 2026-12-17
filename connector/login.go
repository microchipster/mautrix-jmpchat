package connector

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"gosrc.io/xmpp"
	"gosrc.io/xmpp/stanza"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
)

const (
	LoginFlowIDUsernamePassword = "xmpp-pass"
	LoginStepIDUsernamePassword = "xmpp-pass-input"
	LoginStepIDComplete         = "complete"
)

// SimpleLogin represents an ongoing username/password login attempt.
type SimpleLogin struct {
	User *bridgev2.User
	Main *MyConnector
	Log  zerolog.Logger
}

// Ensure SimpleLogin implements the required interface.
var _ bridgev2.LoginProcessUserInput = (*SimpleLogin)(nil)

// Start implements bridgev2.LoginProcessUserInput.
func (sl *SimpleLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	sl.Log.Debug().Msg("Starting username/password login flow")
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepIDUsernamePassword,
		Instructions: l10n.Unlocalized("Enter your bare XMPP JID (e.g., user@cheogram.com) and password."),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{
				{
					Type: bridgev2.LoginInputFieldTypeUsername,
					ID:   "username",
					Name: l10n.Unlocalized("JID"),
				},
				{
					Type: bridgev2.LoginInputFieldTypePassword,
					ID:   "password",
					Name: l10n.Unlocalized("Password"),
				},
			},
		},
	}, nil
}

// SubmitUserInput implements bridgev2.LoginProcessUserInput.
func (sl *SimpleLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	username, err := normalizeLoginJID(input["username"])
	if err != nil {
		return nil, err
	}
	password := input["password"]

	if password == "" {
		return nil, fmt.Errorf("password cannot be empty")
	}

	sl.Log.Info().Str("username", username).Msg("Received login credentials, testing XMPP connection")

	// Verify XMPP credentials by making a test connection
	config := xmpp.Config{
		TransportConfiguration: xmpp.TransportConfiguration{},
		Jid:                    username,
		Credential:             xmpp.Password(password),
		Insecure:               false,
		StreamManagementEnable: true,
	}

	router := xmpp.NewRouter()
	client, err := xmpp.NewClient(&config, router, func(err error) {
		sl.Log.Err(err).Msg("XMPP Error during login test")
	})
	if err != nil {
		sl.Log.Err(err).Msg("Failed to connect to XMPP during login test")
		return nil, fmt.Errorf("failed to connect to XMPP: %w", err)
	}

	err = client.Connect()
	if err != nil {
		sl.Log.Err(err).Msg("Failed to establish XMPP connection")
		return nil, fmt.Errorf("invalid credentials or connection error: %w", err)
	}
	client.Disconnect()

	namespace := uuid.MustParse("f7a4f3e3-5d5a-4a9e-8d8a-3b0b9e8a1b2c")
	loginIDStr := uuid.NewSHA1(namespace, []byte(strings.ToLower(username))).String()
	var loginID networkid.UserLoginID = networkid.UserLoginID(loginIDStr)
	existingLogin, err := sl.Main.bridge.GetExistingUserLoginByID(ctx, loginID)
	if err != nil {
		sl.Log.Err(err).Str("login_id", string(loginID)).Msg("Failed to check for existing user login")
		return nil, fmt.Errorf("failed to check existing login for %q: %w", username, err)
	}
	if existingLogin != nil {
		switch {
		case existingLogin.User == nil:
			return nil, fmt.Errorf("an existing login for %q is in an invalid state; please remove it before logging in again", username)
		case existingLogin.User.MXID != sl.User.MXID:
			return nil, fmt.Errorf("the XMPP account %q is already bridged by another Matrix user", username)
		case existingLogin.ID != "":
			return nil, fmt.Errorf("the XMPP account %q is already logged in for this Matrix user as login %s; use `list-logins` or `logout %s` first", username, existingLogin.ID, existingLogin.ID)
		default:
			return nil, fmt.Errorf("the XMPP account %q is already logged in", username)
		}
	}

	ul, err := sl.User.NewLogin(ctx, &database.UserLogin{
		ID:         loginID,
		RemoteName: username,
		RemoteProfile: status.RemoteProfile{
			Name: username,
		},
		Metadata: &LoginMetadata{
			RemoteUserID: username,
			AccessToken:  password,
		},
	}, &bridgev2.NewLoginParams{})
	if err != nil {
		sl.Log.Err(err).Msg("Failed to create user login entry")
		return nil, fmt.Errorf("failed to create user login: %w", err)
	}

	sl.Log.Info().Str("login_id", string(ul.ID)).Msg("Successfully 'logged in' and created user login")
	// NewLogin persists the row only after LoadUserLogin returns. Do follow-up
	// space work afterwards so it cannot update a login row before it exists.
	go sl.Main.ensureSpaceRoomAndPopulate(ul)

	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: l10n.Unlocalized(fmt.Sprintf("Successfully logged in as '%s'", username)),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}

func normalizeLoginJID(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", fmt.Errorf("username cannot be empty")
	}

	jid, err := stanza.NewJid(input)
	if err != nil {
		return "", fmt.Errorf("invalid XMPP JID: %w", err)
	}
	if jid.Node == "" {
		return "", fmt.Errorf("XMPP login requires a bare user JID")
	}
	if jid.Resource != "" {
		return "", fmt.Errorf("XMPP login requires a bare JID without resource")
	}
	return jid.Bare(), nil
}

// Cancel implements bridgev2.LoginProcessUserInput.
func (sl *SimpleLogin) Cancel() {
	sl.Log.Debug().Msg("Login process cancelled")
}
