package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/heroiclabs/nakama-common/runtime"
)

// Echo configs: a player's saved config.json files (up to echoConfigMax), set with /echo-config in Discord and
// listed in game by EVR-Runtime (echo/configs), whose CHANGE CONFIG popup restarts Echo on another one.
//
// A config holds the player's login for that server (in its URLs), so it is stored for its owner only (no client
// read or write), taken from a modal (never from a visible command option) and never repeated in a reply.

const (
	echoConfigCollection = "EchoConfigs"
	echoConfigKey        = "configs"
	echoConfigMax        = 4
	echoConfigNameMax    = 24
	echoConfigBytesMax   = 4000 // a Discord paragraph input's limit
	echoConfigModalID    = "echo_config_modal"
	echoConfigCommand    = "echo-config"
)

// echoConfigHosts are the config.json keys of the game's services; a config needs the first two.
var echoConfigHosts = []string{"configservice_host", "loginservice_host", "matchingservice_host",
	"transactionservice_host", "serverdb_host", "apiservice_host"}

type echoConfig struct {
	Name   string    `json:"name"`
	Config string    `json:"config"` // the config.json text, as pasted (validated)
	Saved  time.Time `json:"saved"`
}

type echoConfigList struct {
	Configs []echoConfig `json:"configs"`
}

// echoConfigCleanName: the name as shown in game (printable ASCII, spaces folded, at most echoConfigNameMax).
func echoConfigCleanName(name string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.TrimSpace(name) {
		if r < 0x20 || r > 0x7e {
			continue
		}
		if r == ' ' {
			if space {
				continue
			}
			space = true
		} else {
			space = false
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > echoConfigNameMax {
		out = strings.TrimSpace(out[:echoConfigNameMax])
	}
	return out
}

// echoConfigValidate checks a pasted config.json: a JSON object with the config and login service hosts as
// ws/wss/http/https URLs. Returns the config compacted.
func echoConfigValidate(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("the config is empty")
	}
	if len(text) > echoConfigBytesMax {
		return "", fmt.Errorf("the config is longer than %d characters", echoConfigBytesMax)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return "", errors.New("the config is not valid JSON (paste the whole config.json)")
	}
	for _, key := range echoConfigHosts[:2] {
		v, ok := doc[key].(string)
		if !ok || strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("the config has no %s", key)
		}
	}
	for _, key := range echoConfigHosts {
		v, ok := doc[key]
		if !ok {
			continue
		}
		s, isText := v.(string)
		if !isText {
			return "", fmt.Errorf("%s is not text", key)
		}
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss" && u.Scheme != "http" && u.Scheme != "https") {
			return "", fmt.Errorf("%s is not a ws, wss, http or https address", key)
		}
	}
	compact, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(compact), nil
}

// echoConfigServer is the address a config connects to (its config service's host and port), without any login.
func echoConfigServer(config string) string {
	var doc map[string]any
	if json.Unmarshal([]byte(config), &doc) != nil {
		return ""
	}
	s, _ := doc["configservice_host"].(string)
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return u.Host
}

// echoConfigUpsert saves `name`: it replaces a config of the same name (case ignored), else it is added when there
// is room. The list stays in saved order, oldest first.
func echoConfigUpsert(list []echoConfig, name, config string, now time.Time) ([]echoConfig, error) {
	for i := range list {
		if strings.EqualFold(list[i].Name, name) {
			list[i] = echoConfig{Name: name, Config: config, Saved: now}
			return list, nil
		}
	}
	if len(list) >= echoConfigMax {
		return list, fmt.Errorf("you already have %d configs (%s): remove one with /%s remove:<name>",
			echoConfigMax, echoConfigNames(list), echoConfigCommand)
	}
	return append(list, echoConfig{Name: name, Config: config, Saved: now}), nil
}

// echoConfigRemove drops the config named `name` (case ignored); false when there is none.
func echoConfigRemove(list []echoConfig, name string) ([]echoConfig, bool) {
	for i := range list {
		if strings.EqualFold(list[i].Name, strings.TrimSpace(name)) {
			return append(list[:i:i], list[i+1:]...), true
		}
	}
	return list, false
}

func echoConfigNames(list []echoConfig) string {
	names := make([]string, 0, len(list))
	for _, c := range list {
		names = append(names, c.Name)
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

func echoConfigLoad(ctx context.Context, nk runtime.NakamaModule, userID string) ([]echoConfig, string, error) {
	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{{Collection: echoConfigCollection, Key: echoConfigKey, UserID: userID}})
	if err != nil {
		return nil, "", err
	}
	if len(objs) == 0 {
		return nil, "", nil
	}
	var list echoConfigList
	if err := json.Unmarshal([]byte(objs[0].Value), &list); err != nil {
		return nil, "", fmt.Errorf("stored configs unreadable: %w", err)
	}
	return list.Configs, objs[0].Version, nil
}

// echoConfigStore writes the list if it is still at `version` ("" when there was none).
func echoConfigStore(ctx context.Context, nk runtime.NakamaModule, userID, version string, list []echoConfig) error {
	value, err := json.Marshal(echoConfigList{Configs: list})
	if err != nil {
		return err
	}
	write := &runtime.StorageWrite{Collection: echoConfigCollection, Key: echoConfigKey, UserID: userID, Value: string(value),
		Version: version, PermissionRead: runtime.STORAGE_PERMISSION_NO_READ, PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE}
	if version == "" {
		write.Version = "*" // only if it still does not exist
	}
	_, err = nk.StorageWrite(ctx, []*runtime.StorageWrite{write})
	return err
}

// --- Discord ---

var echoConfigCommandDef = &discordgo.ApplicationCommand{
	Name:        echoConfigCommand,
	Description: "Save an Echo config.json to switch to from the game's CHANGE CONFIG (up to 4).",
	Options: []*discordgo.ApplicationCommandOption{
		{
			Type:        discordgo.ApplicationCommandOptionString,
			Name:        "remove",
			Description: "Remove the saved config with this name instead.",
			Required:    false,
		},
	},
}

func echoConfigModal() *discordgo.InteractionResponse {
	return &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseModal,
		Data: &discordgo.InteractionResponseData{
			CustomID: echoConfigModalID,
			Title:    "Save an Echo config",
			Components: []discordgo.MessageComponent{
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.TextInput{
					CustomID: "name", Label: "Name (shown in game)", Style: discordgo.TextInputShort, Required: true,
					MaxLength: echoConfigNameMax, Placeholder: "e.g. EchoVRCE"}}},
				discordgo.ActionsRow{Components: []discordgo.MessageComponent{discordgo.TextInput{
					CustomID: "config", Label: "config.json (paste the whole file)", Style: discordgo.TextInputParagraph,
					Required: true, MaxLength: echoConfigBytesMax, Placeholder: "{ \"configservice_host\": ... }"}}},
			},
		},
	}
}

// handleEchoConfigCommand: /echo-config opens the modal; /echo-config remove:<name> removes one.
func (d *DiscordAppBot) handleEchoConfigCommand(ctx context.Context, logger runtime.Logger, s *discordgo.Session,
	i *discordgo.InteractionCreate, userID string) error {
	if userID == "" {
		return simpleInteractionResponse(s, i, "Link your Echo account first, then save configs with /"+echoConfigCommand+".")
	}
	remove := ""
	for _, o := range i.ApplicationCommandData().Options {
		if o.Name == "remove" {
			remove = o.StringValue()
		}
	}
	if strings.TrimSpace(remove) == "" {
		return s.InteractionRespond(i.Interaction, echoConfigModal())
	}
	list, version, err := echoConfigLoad(ctx, d.nk, userID)
	if err != nil {
		return err
	}
	list, ok := echoConfigRemove(list, remove)
	if !ok {
		return simpleInteractionResponse(s, i, fmt.Sprintf("No config named %q. Saved: %s.", remove, echoConfigNames(list)))
	}
	if err := echoConfigStore(ctx, d.nk, userID, version, list); err != nil {
		return err
	}
	logger.WithField("user_id", userID).WithField("name", remove).Info("echo config removed")
	return simpleInteractionResponse(s, i, fmt.Sprintf("Removed %q. Saved: %s.", remove, echoConfigNames(list)))
}

func (d *DiscordAppBot) handleEchoConfigModalSubmit(ctx context.Context, logger runtime.Logger, s *discordgo.Session,
	i *discordgo.InteractionCreate) error {
	discordID := ""
	if i.Member != nil && i.Member.User != nil {
		discordID = i.Member.User.ID
	} else if i.User != nil {
		discordID = i.User.ID
	}
	userID := d.cache.DiscordIDToUserID(discordID)
	if userID == "" {
		return simpleInteractionResponse(s, i, "Link your Echo account first, then save configs with /"+echoConfigCommand+".")
	}
	data := i.ModalSubmitData()
	name := echoConfigCleanName(modalTextInputValue(data, 0, 0))
	if name == "" {
		return simpleInteractionResponse(s, i, "The name needs at least one letter or number.")
	}
	config, err := echoConfigValidate(modalTextInputValue(data, 1, 0))
	if err != nil {
		return simpleInteractionResponse(s, i, "Not saved: "+err.Error()+".")
	}
	list, version, err := echoConfigLoad(ctx, d.nk, userID)
	if err != nil {
		return err
	}
	list, err = echoConfigUpsert(list, name, config, time.Now().UTC())
	if err != nil {
		return simpleInteractionResponse(s, i, "Not saved: "+err.Error()+".")
	}
	if err := echoConfigStore(ctx, d.nk, userID, version, list); err != nil {
		return err
	}
	logger.WithField("user_id", userID).WithField("name", name).WithField("server", echoConfigServer(config)).Info("echo config saved")
	return simpleInteractionResponse(s, i, fmt.Sprintf("Saved %q (server %s). In Echo: CHANGE CONFIG on the main menu. Saved: %s.",
		name, echoConfigServer(config), echoConfigNames(list)))
}

// --- RPC ---

type echoConfigsReply struct {
	Configs []echoConfigsReplyRow `json:"configs"`
}

type echoConfigsReplyRow struct {
	Name   string `json:"name"`
	Server string `json:"server"` // host:port of its config service, for INFO
	Saved  string `json:"saved"`  // RFC 3339
	Config string `json:"config"` // the config.json text
}

// EchoConfigsRPC (echo/configs): the caller's saved configs, oldest first.
func EchoConfigsRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	userID, ok := ctx.Value(runtime.RUNTIME_CTX_USER_ID).(string)
	if !ok || userID == "" {
		return "", runtime.NewError("no user", StatusUnauthenticated)
	}
	list, _, err := echoConfigLoad(ctx, nk, userID)
	if err != nil {
		return "", err
	}
	sort.SliceStable(list, func(a, b int) bool { return list[a].Saved.Before(list[b].Saved) })
	out := echoConfigsReply{Configs: make([]echoConfigsReplyRow, 0, len(list))}
	for _, c := range list {
		out.Configs = append(out.Configs, echoConfigsReplyRow{Name: c.Name, Server: echoConfigServer(c.Config),
			Saved: c.Saved.Format(time.RFC3339), Config: c.Config})
	}
	b, err := json.Marshal(out)
	return string(b), err
}

func init() { mainSlashCommands = append(mainSlashCommands, echoConfigCommandDef) }
