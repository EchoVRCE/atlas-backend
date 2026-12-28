package server

import (
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// The mean ping of a server is the mean of those who measured it: the ping of one player does not shrink with the number of
// players who never saw the server.
func TestServerChoice_MeanIsOverThoseWhoMeasured(t *testing.T) {
	w := newBuilderWorld(t)
	for measured := 1; measured <= 8; measured++ {
		match := w.match(uuid.Must(uuid.NewV4()), evr.ModeArenaPublic, 8)
		for i, p := range match {
			p.Properties["rtt_known"] = 70.0
			if i < measured {
				p.Properties["rtt_new"] = 100.0
			}
		}
		mean, _ := w.builder.rankEndpointsByAverageLatency(match)
		require.Equal(t, 70, mean["known"], "%d of 8 measured the new server", measured)
		require.Equal(t, 100, mean["new"], "%d of 8 measured the new server", measured)
	}
}

// Of two free servers the match gets the one all eight reach with 70 ms, not the one a single player measured, with 180 ms.
func TestServerChoice_ServerOfOneFarPingIsNotTheBest(t *testing.T) {
	known, unknown := EncodeEndpointID("198.51.100.1"), EncodeEndpointID("198.51.100.2")
	for range 4 { // the servers are listed in any order
		w := newBuilderWorld(t)
		guild := uuid.Must(uuid.NewV4())
		w.free(guild, 2)
		ids := map[string]string{} // endpoint ID by match ID
		for id, label := range w.servers.free {
			ids[id] = EncodeEndpointID(label.GameServer.Endpoint.ExternalIP.String())
		}
		match := w.match(guild, evr.ModeArenaPublic, 8)
		for i, p := range match {
			p.Properties[RTTPropertyPrefix+known] = 70.0
			if i == 0 {
				p.Properties[RTTPropertyPrefix+unknown] = 180.0
			}
		}
		id, err := w.builder.buildMatch(w.builder.logger, match)
		require.NoError(t, err)
		require.Equal(t, known, ids[id.String()], "the match is on the server one player measured, with 180 ms")
	}
}
