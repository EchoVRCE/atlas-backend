package server

import (
	"errors"
	"testing"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// The bot's "Failed to allocate game server" line carries its error and settings as fields, and its message is the
// message alone.
func TestLogAllocateFailed_ErrorAndSettingsAreFields(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	settings := &MatchSettings{Mode: evr.ModeArenaPrivate, Description: "a scrim"}

	logAllocateFailed(NewRuntimeGoLogger(zap.New(core)), errors.New("no servers"), settings)

	if logs.Len() != 1 {
		t.Fatalf("%d lines, want one", logs.Len())
	}
	line := logs.All()[0]
	if line.Level != zapcore.WarnLevel || line.Message != "Failed to allocate game server" {
		t.Errorf("the line is %s %q", line.Level, line.Message)
	}
	fields := line.ContextMap()
	if fields["error"] != "no servers" {
		t.Errorf("error = %v", fields["error"])
	}
	if fields["settings"] != settings {
		t.Errorf("settings = %v", fields["settings"])
	}
}
