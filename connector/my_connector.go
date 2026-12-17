package connector

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/configupgrade"
	"go.mau.fi/util/l10n"
	"go.opentelemetry.io/otel/attribute"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	matrixbridge "maunium.net/go/mautrix/bridgev2/matrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Ensure MyConnector implements NetworkConnector.
var _ bridgev2.NetworkConnector = (*MyConnector)(nil)

// MyConnector implements the NetworkConnector interface.
type MyConnector struct {
	log    zerolog.Logger
	bridge *bridgev2.Bridge
	config *SimpleConfig

	// tel is the optional OpenTelemetry tracer provider (nil when tracing is disabled).
	tel *telemetry

	// extn is the optional build-tag extension (SIP calls in the sipcalls build).
	extn     connectorExtension
	extnOnce sync.Once

	// ttlMu guards ttlCancel and ttlState (Matrix history retention).
	ttlMu     sync.Mutex
	ttlCancel context.CancelFunc
	ttlState  ttlState
}

// NewMyConnector creates a new instance of MyConnector.
func NewMyConnector(log zerolog.Logger) *MyConnector {
	return &MyConnector{
		log: log.With().Str("component", "network-connector").Logger(),
		config: &SimpleConfig{
			ContactNameSuffix: defaultContactNameSuffix,
			HistoryTTL:        DefaultHistoryTTLConfig(),
		},
	}
}

// Init initializes the connector with the bridge instance.
func (c *MyConnector) Init(br *bridgev2.Bridge) {
	c.bridge = br
	c.log = c.bridge.Log
	c.log.Info().Msg("MyConnector Init called")
	if !c.bridge.Config.PersonalFilteringSpaces {
		c.bridge.Config.PersonalFilteringSpaces = true
		c.log.Info().Msg("Enabled personal_filtering_spaces by default")
	}
	if proc, ok := c.bridge.Commands.(*commands.Processor); ok {
		for _, handler := range myCommandHandlers() {
			proc.AddHandler(handler)
		}
		c.extensionRegisterCommands(proc)
		c.log.Info().Msg("Registered custom commands")
	} else {
		c.log.Warn().Msg("Command processor not available for custom commands")
	}
}

// myCommandHandlers returns the custom management-room handlers, each wrapped in a telemetry span.
func myCommandHandlers() []*commands.FullHandler {
	handlers := []*commands.FullHandler{
		CommandPing,
		CommandSync,
		CommandSyncStatus,
		CommandStartChat,
		CommandJMPAccount,
		CommandHelpGuide,
		CommandListContacts,
		CommandListContacted,
		CommandBlockContact,
		CommandReportContact,
		CommandListUsers,
		CommandListLogins,
		CommandSetContactName,
		CommandAddToRoster,
		CommandRemoveFromRoster,
		CommandSearchRoster,
		CommandSyncRoster,
		CommandAvatarProbe,
		CommandAvatarRefresh,
		CommandCallHistory,
		CommandCardDAVLogin,
		CommandCardDAVLogout,
		CommandCardDAVStatus,
		CommandCardDAVSync,
		CommandCardDAVClear,
		CommandCardDAVUnlock,
		CommandCardDAVLock,
		CommandCardDAVReset,
		CommandClearContactNames,
		CommandAutoRename,
		matrixbridge.CommandDiscardMegolmSession,
		CommandMatrixEncryptionResync,
		CommandMatrixEncryptionReset,
		CommandJoinRoom,
		CommandMUCNick,
		CommandMUCNickDefault,
		CommandBookmarksSync,
		CommandRemoveBookmark,
		CommandListDiscoveredRooms,
		CommandListRooms,
		CommandListUnnamedContacts,
		CommandGatewayActions,
		CommandGatewayForm,
		CommandGatewaySubmit,
		CommandDeleteAllPortals,
		CommandPruneLogins,
		CommandDeleteSpamRooms,
		CommandPruneRooms,
		CommandPruneDuplicates,
		CommandTTL,
		CommandDeleteRoom,
		CommandRebindRoom,
		CommandRebindAll,
		CommandReplaceRoom,
		CommandReplaceAll,
		CommandRebindSpace,
		CommandResyncSpace,
		CommandPruneSpaces,
		CommandDeleteSpace,
		CommandLogout,
	}
	for i, handler := range handlers {
		handlers[i] = commandSpanHandler(handler)
	}
	return handlers
}

// GetName implements bridgev2.NetworkConnector.
func (c *MyConnector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "JMPChat",
		NetworkURL:           "https://jmp.chat",
		NetworkIcon:          "",
		NetworkID:            "jmpchat",
		BeeperBridgeType:     "jmpchat",
		DefaultPort:          29319,
		DefaultCommandPrefix: "!jmpchat",
	}
}

// GetNetworkID implements bridgev2.NetworkConnector.
func (c *MyConnector) GetNetworkID() string {
	return c.GetName().NetworkID
}

// GetCapabilities implements bridgev2.NetworkConnector.
func (c *MyConnector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				CreateDM:    true,
				LookupPhone: true,
				AnyPhone:    true,
				ContactList: true,
			},
			GroupCreation: map[string]bridgev2.GroupTypeCapabilities{
				"default": {
					TypeDescription: "Cheogram phone-number group chat",
					Name: bridgev2.GroupFieldCapability{
						Allowed: true,
					},
					Participants: bridgev2.GroupFieldCapability{
						Allowed:   true,
						Required:  true,
						MinLength: 2,
					},
				},
			},
		},
	}
}

// GetDBMetaTypes implements bridgev2.NetworkConnector.
func (c *MyConnector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		Portal: func() any {
			return &PortalMetadata{}
		},
		Ghost: func() any {
			return &GhostMetadata{}
		},
		Message: func() any {
			return &MessageMetadata{}
		},
		UserLogin: func() any {
			return &LoginMetadata{}
		},
	}
}

// GetLoginFlows implements bridgev2.NetworkConnector.
func (c *MyConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{{
		ID:          LoginFlowIDUsernamePassword,
		Name:        l10n.Unlocalized("Username & Password"),
		Description: l10n.Unlocalized("Log in using a bare XMPP JID and password; credentials are validated by connecting to the XMPP server."),
	}}
}

// CreateLogin implements bridgev2.NetworkConnector.
func (c *MyConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != LoginFlowIDUsernamePassword {
		return nil, fmt.Errorf("unsupported login flow ID: %s", flowID)
	}
	return &SimpleLogin{
		User: user,
		Main: c,
		Log:  user.Log.With().Str("action", "login").Str("flow", flowID).Logger(),
	}, nil
}

// GetConfig implements bridgev2.NetworkConnector.
func (c *MyConnector) GetConfig() (string, any, configupgrade.Upgrader) {
	if c.config == nil {
		c.config = &SimpleConfig{
			ContactNameSuffix: defaultContactNameSuffix,
			HistoryTTL:        DefaultHistoryTTLConfig(),
			CardDAV:           CardDAVConfig{DefaultCountryCode: defaultCardDAVCountryCode},
		}
	}
	return "simple-config.yaml", c.config, nil
}

// GetBridgeInfoVersion implements bridgev2.NetworkConnector.
func (c *MyConnector) GetBridgeInfoVersion() (int, int) {
	return 1, 0
}

// Start implements bridgev2.NetworkConnector.
func (c *MyConnector) Start(ctx context.Context) error {
	setCardDAVProcessKeyResolver(func() ([]byte, error) {
		if c.config == nil {
			return cardDAVEncryptionKey(CardDAVConfig{})
		}
		return cardDAVEncryptionKey(c.config.CardDAV)
	})
	c.log.Info().Msg("MyConnector Start called")
	if c.bridge == nil {
		c.log.Error().Msg("MyConnector started without bridge instance")
		return nil
	}

	tel, err := initTelemetry(ctx, c.log)
	if err != nil {
		c.log.Warn().Err(err).Msg("OpenTelemetry tracing disabled: initialization failed")
	} else {
		c.tel = tel
	}
	ctx, span := c.startSpan(ctx, "bridge.start")
	defer span.End()

	if err := c.extensionStart(ctx); err != nil {
		c.log.Error().Err(err).Msg("Failed to start connector extension")
		return fmt.Errorf("start connector extension: %w", err)
	}

	userIDs, err := c.bridge.DB.UserLogin.GetAllUserIDsWithLogins(ctx)
	if err != nil {
		c.log.Error().Err(err).Msg("Failed to inspect stored JMP.chat logins at startup")
		return nil
	}
	span.SetAttributes(attribute.Int("xmpp.login_count", len(userIDs)))
	c.log.Warn().Int("login_count", len(userIDs)).Msg("JMP.chat startup login inventory")
	if len(userIDs) == 0 {
		c.log.Warn().Msg("No stored JMP.chat logins found; no XMPP connection will be started")
	}
	c.startHistoryTTLLoop()
	return nil
}

// Stop implements bridgev2.NetworkConnector.
func (c *MyConnector) Stop() {
	c.log.Info().Msg("MyConnector Stop called")
	c.stopHistoryTTLLoop()
	c.extensionStop()
	if c.tel != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		c.tel.shutdown(ctx)
	}
}

// LoadUserLogin implements bridgev2.NetworkConnector.
func (c *MyConnector) LoadUserLogin(ctx context.Context, login *bridgev2.UserLogin) error {
	c.log.Info().
		Str("user_id", string(login.ID)).
		Str("remote_name", login.RemoteName).
		Str("mxid", string(login.User.MXID)).
		Msg("LoadUserLogin called")

	client := &MyNetworkClient{
		log:       c.log.With().Str("user_id", string(login.ID)).Logger(),
		bridge:    c.bridge,
		login:     login,
		connector: c,
	}

	login.Client = client

	c.extensionLoginLoaded(login, client)

	c.log.Info().
		Str("user_id", string(login.ID)).
		Str("remote_name", login.RemoteName).
		Interface("client_type", client).
		Msg("Created and stored MyNetworkClient")

	return nil
}

func (c *MyConnector) ensureSpaceRoomAndPopulate(login *bridgev2.UserLogin) {
	if !c.bridge.Config.PersonalFilteringSpaces {
		return
	}
	ctx := context.Background()
	user := login.User
	log := c.log.With().Str("user_mxid", string(user.MXID)).Str("login_id", string(login.ID)).Logger()
	ctx = log.WithContext(ctx)

	hadMgmtRoom := user.ManagementRoom != ""
	spaceRoom, err := login.GetSpaceRoom(ctx)
	if err != nil {
		log.Err(err).Msg("Failed to get space room")
		return
	}
	if spaceRoom == "" {
		log.Debug().Msg("Space room not available")
		return
	}
	log.Info().Stringer("space_room", spaceRoom).Msg("Ensured personal space room")

	c.ensureManagementRoomInSpace(ctx, login, spaceRoom, !hadMgmtRoom)
	c.addExistingPortalsToSpace(ctx, login)
}

func (c *MyConnector) ensureManagementRoomInSpace(ctx context.Context, login *bridgev2.UserLogin, spaceRoom id.RoomID, sendHelp bool) {
	user := login.User
	log := zerolog.Ctx(ctx)
	mgmtRoom := user.ManagementRoom
	if mgmtRoom == "" {
		log.Debug().Msg("Management room not available yet, skipping space link")
		return
	}
	if sendHelp {
		sendNotice(c.bridge.Bot, mgmtRoom, managementRoomHelpText())
	}

	_, err := c.bridge.Bot.SendState(ctx, spaceRoom, event.StateSpaceChild, mgmtRoom.String(), &event.Content{
		Parsed: &event.SpaceChildEventContent{
			Via: []string{c.bridge.Matrix.ServerName()},
		},
	}, time.Now())
	if err != nil {
		log.Err(err).Stringer("space_room", spaceRoom).Stringer("mgmt_room", mgmtRoom).Msg("Failed to add management room to space")
		return
	}
	log.Debug().Stringer("space_room", spaceRoom).Stringer("mgmt_room", mgmtRoom).Msg("Added management room to space")
}

func managementRoomHelpText() string {
	return "Quick help:\n" +
		"- login <jid>\n" +
		"- logout [login_id]\n" +
		"- logout [login_id] purge\n" +
		"- delete-all-portals yes\n" +
		"- delete-spam-rooms [yes]\n" +
		"- prune-logins [yes]\n" +
		"- prune-rooms [empty] [dry-run|confirm] [days] (default 30d, or 'empty' for creation-only rooms)\n" +
		"- prune-duplicates [dry-run|confirm]\n" +
		"- ttl status | ttl run [--dry-run|--apply]\n" +
		"- delete-room <room_id|jid>\n" +
		"- rebind-room <target_jid_or_phone> <matrix_room_id>\n" +
		"- rebind-all [dry-run|confirm]\n" +
		"- replace-room <room_id|jid> [delete-old]\n" +
		"- replace-all [delete-old] [dry-run|confirm]\n" +
		"- rebind-space <space_room_id>\n" +
		"- resync-space\n" +
		"- prune-spaces [dry-run|confirm]\n" +
		"- delete-space <space_room_id> [--force]\n" +
		"Matrix encryption recovery:\n" +
		"  - discard-session (in the affected room): clear one room's stuck Megolm session so Matrix can request fresh keys for that room; use this when only one room shows decrypt errors\n" +
		"  - resync-matrix-encryption: refresh Matrix encryption state after a decrypt error, device mismatch, or missing keys; keeps rooms and history\n" +
		"  - reset-matrix-encryption yes: rebuild Matrix crypto state if resync still fails, for stale device/signing-key problems; keeps rooms and history\n" +
		"- ping\n" +
		"- sync [full|30d] (default 30d; 'full' also recreates empty rooms)\n" +
		"- sync-status\n" +
		"- create [--name <name>] <jid> [jid...]\n" +
		"- list-contacts\n" +
		"- list-contacted\n" +
		"- block [--report] <jid>\n" +
		"- report <jid>\n" +
		"- gateway-actions [jid]\n" +
		"- gateway-form <jid> <node>\n" +
		"- gateway-submit <session> field=value\n" +
		"- list-logins [--verbose]\n" +
		"- list-users\n" +
		"- set-contact-name <jid> <name>\n" +
		"- auto-rename\n" +
		"- join-room <room_jid> [full|<duration>]\n" +
		"- remove-bookmark <room_jid>\n" +
		"- list-rooms [all|dm|group|orphans|space|stale]\n" +
		"- list-discovered-rooms\n" +
		"- list-unnamed-contacts"
}

func (c *MyConnector) addExistingPortalsToSpace(ctx context.Context, login *bridgev2.UserLogin) {
	log := zerolog.Ctx(ctx)
	userPortals, err := c.bridge.DB.UserPortal.GetAllForLogin(ctx, login.UserLogin)
	if err != nil {
		log.Err(err).Msg("Failed to list portals for space sync")
		return
	}
	for _, userPortal := range userPortals {
		portal, err := c.bridge.GetExistingPortalByKey(ctx, userPortal.Portal)
		if err != nil || portal == nil {
			continue
		}
		if err := login.AddPortalToSpace(ctx, portal, userPortal.CopyWithoutValues()); err != nil {
			log.Err(err).Msg("Failed to add portal to space")
		}
	}
}
