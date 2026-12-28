package server

import (
	"context"
	"encoding"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// openMatchFields are the fields of the match index that anybody may search on.
// A "*" stands for the keys of a map.
var openMatchFields = []string{
	"_id", "node", "tick_rate", "handler_name", "create_time",

	"label.id", "label.open", "label.locked_at", "label.lobby_type", "label.mode", "label.level", "label.size",
	"label.player_count", "label.reservation_count", "label.rating_mu", "label.game_status", "label.team_size",
	"label.limit", "label.player_limit", "label.features", "label.group_id", "label.spawned_by", "label.owner",
	"label.classification", "label.start_time", "label.created_at", "label.description", "label.team_alignments.*",

	"label.game_state.blue_score", "label.game_state.orange_score", "label.game_state.match_over",
	"label.game_state.equilibrium_coefficient", "label.game_state.teams.*.strength", "label.game_state.teams.*.predict_win",
	"label.game_state.round_clock.duration", "label.game_state.round_clock.elapsed",
	"label.game_state.session_scoreboard.game_time_ns", "label.game_state.session_scoreboard.round_duration_ns",
	"label.game_state.session_scoreboard.updated_at", "label.game_state.session_scoreboard.paused_at",
	"label.game_state.session_scoreboard.pause_duration_ns",

	"label.session_settings.appid", "label.session_settings.gametype", "label.session_settings.level",
	"label.session_settings.features", "label.session_settings.ai_difficulty",

	"label.broadcaster.node", "label.broadcaster.username", "label.broadcaster.oper", "label.broadcaster.group_ids",
	"label.broadcaster.version_lock", "label.broadcaster.app_id", "label.broadcaster.default_region",
	"label.broadcaster.region_codes", "label.broadcaster.server_id", "label.broadcaster.features", "label.broadcaster.tags",
	"label.broadcaster.designated_modes", "label.broadcaster.installed_levels", "label.broadcaster.time_step_usecs",
	"label.broadcaster.native", "label.broadcaster.native_version", "label.broadcaster.city", "label.broadcaster.region", "label.broadcaster.country_code",

	"label.players.display_name", "label.players.party_id", "label.players.is_reservation", "label.players.team",
	"label.players.join_time_ns", "label.players.rating_mu", "label.players.rating_sigma", "label.players.username",
	"label.players.discord_id", "label.players.user_id", "label.players.evr_id", "label.players.ping_ms",
	"label.players.matchmaking_at", "label.players.reservation_kind", "label.players.reservation_expiry",
	"label.players.reservation_id",
}

// labelIndexFields are the index fields that a value of typ makes under path.
func labelIndexFields(typ reflect.Type, path string) []string {
	textMarshaler, jsonMarshaler := reflect.TypeFor[encoding.TextMarshaler](), reflect.TypeFor[json.Marshaler]()
	for typ.Kind() == reflect.Pointer || (typ.Kind() == reflect.Slice && !typ.Implements(textMarshaler)) {
		typ = typ.Elem()
	}
	switch {
	case typ.Implements(textMarshaler), typ.Implements(jsonMarshaler):
		return []string{path}
	case typ.Kind() == reflect.Map:
		return labelIndexFields(typ.Elem(), path+".*")
	case typ.Kind() != reflect.Struct:
		return []string{path}
	}
	var fields []string
	for i := range typ.NumField() {
		field := typ.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields = append(fields, labelIndexFields(field.Type, path+"."+name)...)
	}
	return fields
}

func TestMatchFields_EveryFieldIsClassified(t *testing.T) {
	// What the index holds beside the label, from a match as it is indexed.
	label := newLocationTestLabel(t)
	label.GameServer.SessionID = uuid.Must(uuid.NewV4())
	entry := &MatchIndexEntry{Node: "node", LabelString: label.GetLabel(), HandlerName: "handler", TickRate: 10, CreateTime: 1}
	require.NoError(t, json.Unmarshal([]byte(entry.LabelString), &entry.Label))
	document, err := MapMatchIndexEntry(label.ID.String(), entry)
	require.NoError(t, err)
	var indexed []string
	for _, field := range *document {
		indexed = append(indexed, field.Name())
	}

	fields := labelIndexFields(reflect.TypeFor[MatchLabel](), "label")
	for _, field := range slices.Concat(fields, indexed) {
		open, private := slices.Contains(openMatchFields, field), slices.Contains(privateMatchFields, field)
		if open == private {
			t.Errorf("the match index field %q is open: %v, private: %v. If it tells an address, a place or a login's id, put it in privateMatchFields, else in openMatchFields", field, open, private)
		}
	}

	// The private names are those of the index: a renamed field does not slip out.
	for _, field := range privateMatchFields {
		require.Contains(t, indexed, field)
	}
	for _, field := range openMatchFields {
		if strings.HasPrefix(field, "label.") && !slices.Contains(fields, field) {
			t.Errorf("openMatchFields has %q, which the label no longer has", field)
		}
	}
}

// The hooks are the server's: a request as the API makes it is refused, with the reason and its code.
func TestRegisterMatchListHooks_RefusesAnAddressSearch(t *testing.T) {
	initializer := newGuardTestInitializer()
	initializer.afterReq = &RuntimeAfterReqFunctions{}
	initializer.logger = NewRuntimeGoLogger(zap.NewNop())
	initializer.db = openStubMembershipDB(t, false)
	require.NoError(t, registerMatchListHooks(initializer))
	require.NotNil(t, initializer.afterReq.afterListMatchesFunction)

	list := func(query string) (*api.ListMatchesRequest, error, codes.Code) { //nolint:staticcheck // the hook's own order
		return initializer.beforeReq.beforeListMatchesFunction(context.Background(), zap.NewNop(), uuid.Must(uuid.NewV4()).String(), "player",
			map[string]string{}, 0, "", "", &api.ListMatchesRequest{Query: wrapperspb.String(query)})
	}
	_, err, code := list("+label.broadcaster.endpoint:x")
	require.ErrorContains(t, err, GroupGlobalPrivateDataAccess)
	require.Equal(t, codes.PermissionDenied, code)

	in, err, code := list("+label.mode:echo_arena")
	require.NoError(t, err)
	require.Equal(t, codes.OK, code)
	require.Equal(t, "+label.mode:echo_arena", in.GetQuery().GetValue())
}
