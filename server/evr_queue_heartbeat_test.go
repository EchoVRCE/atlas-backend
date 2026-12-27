package server

import (
	"context"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const frameLoginSettings = 0xed5be2c3632155f1 // SNSLoginSettings

// How often a game polls the matchmaker queue, as the settings record sets it and as a login puts it on the wire. All the
// logins are made to one running service: an edit of the record reaches the clients that log in after it is read. With
// the setting absent, or held to 1, the answer is byte for byte the one from before the setting existed.
func TestQueueHeartbeatIntervalSetting(t *testing.T) {
	prevSettings, prevSignal := serviceSettings.Load(), serviceSettingsLoaded
	t.Cleanup(func() { serviceSettings.Store(prevSettings); serviceSettingsLoaded = prevSignal })
	serviceSettings.Store(nil)
	serviceSettingsLoaded = newSettingsLoadedSignal()

	ctx, logger, nk := context.Background(), NewRuntimeGoLogger(zap.NewNop()), newOCCTestNakamaModule()
	rig := newRegistrationRig(t, zap.NewNop())

	tests := []struct {
		name   string
		stored string // the settings record
		want   float64
	}{
		{"unset", `{"link_instructions":"Type /link"}`, 1},
		{"5", `{"queue_heartbeat_interval_seconds":5}`, 5},
		{"2.5", `{"queue_heartbeat_interval_seconds":2.5}`, 2.5},
		{"30", `{"queue_heartbeat_interval_seconds":30}`, 30},
		{"999", `{"queue_heartbeat_interval_seconds":999}`, 30},
		{"0", `{"queue_heartbeat_interval_seconds":0}`, 1},
		{"-5", `{"queue_heartbeat_interval_seconds":-5}`, 1},
		{"null", `{"queue_heartbeat_interval_seconds":null}`, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nk.seedObject(SystemUserID, ServiceSettingsStorageCollection, ServiceSettingStorageKey, tt.stored)
			_, err := ServiceSettingsLoad(ctx, logger, nk) // as at boot and every 30 seconds
			require.NoError(t, err)

			xpid := loginTestXPID()
			_, err = rig.nk.db.Exec("INSERT INTO user_device (id, user_id) VALUES ($1, $2)", xpid.String(), rig.host)
			require.NoError(t, err)
			answer := rig.loginAnswer(t, xpid, loginProfileJSON(pcBuild))

			msgs, err := evr.ParsePacket(answer)
			require.NoError(t, err)
			require.IsType(t, &evr.LoginSuccess{}, msgs[0], "%v", msgs[0])
			var queues map[string]evr.MatchmakerQueueSpec
			for _, m := range msgs {
				if gs, ok := m.(*evr.GameSettings); ok {
					queues = gs.MatchTypeSpecificMatchmakers
				}
			}
			require.Len(t, queues, len(evr.QueuedMatchTypes))
			for name, queue := range queues {
				require.Equal(t, tt.want, queue.QueueHeartbeatInterval, name)
			}

			// Nothing else in the settings changes with it.
			settings := evr.NewDefaultGameSettings()
			if tt.want != 1 {
				for name, queue := range settings.MatchTypeSpecificMatchmakers {
					queue.QueueHeartbeatInterval = tt.want
					settings.MatchTypeSpecificMatchmakers[name] = queue
				}
			}
			frame, err := evr.Marshal(settings)
			require.NoError(t, err)
			require.Equal(t, framePayload(t, frame, frameLoginSettings), framePayload(t, answer, frameLoginSettings))
		})
	}
}
