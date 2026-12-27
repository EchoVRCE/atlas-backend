package server

import (
	"strings"
	"testing"
	"time"
)

const echoConfigSample = `{"apiservice_host":"http://10.0.0.1:7350/","configservice_host":"ws://10.0.0.1:4280/config",
"loginservice_host":"ws://10.0.0.1:4280/login?discordid=1&password=secret","matchingservice_host":"ws://10.0.0.1:4280/matching",
"transactionservice_host":"ws://10.0.0.1:4280/transaction","serverdb_host":"ws://10.0.0.1:4280/serverdb","publisher_lock":"echovrce"}`

func TestEchoConfigValidateAcceptsAConfigJSON(t *testing.T) {
	got, err := echoConfigValidate("  " + echoConfigSample + "\n")
	if err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	if strings.ContainsAny(got, "\n") || !strings.Contains(got, `"publisher_lock":"echovrce"`) {
		t.Fatalf("not compacted with every key kept: %s", got)
	}
}

func TestEchoConfigValidateRefusesBadConfigs(t *testing.T) {
	for name, text := range map[string]string{
		"empty":      "  ",
		"not json":   "configservice_host=ws://x",
		"array":      `[1,2]`,
		"no login":   `{"configservice_host":"ws://a:1/config"}`,
		"no config":  `{"loginservice_host":"ws://a:1/login"}`,
		"bad scheme": `{"configservice_host":"ftp://a:1/config","loginservice_host":"ws://a:1/login"}`,
		"no host":    `{"configservice_host":"ws:///config","loginservice_host":"ws://a:1/login"}`,
		"not text":   `{"configservice_host":"ws://a:1/config","loginservice_host":"ws://a:1/login","serverdb_host":5}`,
		"too long":   `{"configservice_host":"ws://a:1/config","loginservice_host":"ws://a:1/login","x":"` + strings.Repeat("a", echoConfigBytesMax) + `"}`,
	} {
		if _, err := echoConfigValidate(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEchoConfigServerHasNoLogin(t *testing.T) {
	if got := echoConfigServer(echoConfigSample); got != "10.0.0.1:4280" {
		t.Fatalf("server = %q", got)
	}
	if got := echoConfigServer("nope"); got != "" {
		t.Fatalf("server of junk = %q", got)
	}
}

func TestEchoConfigCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"  EchoVRCE  ":                 "EchoVRCE",
		"my   home\tserver":            "my homeserver",
		"émoji 🎮 name":                 "moji name",
		strings.Repeat("abcdefgh ", 5): "abcdefgh abcdefgh abcdef",
		"   ":                          "",
	} {
		if got := echoConfigCleanName(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}

func TestEchoConfigUpsertReplacesAddsAndStopsAtFour(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	var list []echoConfig
	var err error
	for _, n := range []string{"A", "B", "C", "D"} {
		if list, err = echoConfigUpsert(list, n, "{}", now); err != nil {
			t.Fatalf("add %s: %v", n, err)
		}
	}
	if list, err = echoConfigUpsert(list, "b", `{"x":1}`, now.Add(time.Hour)); err != nil || len(list) != 4 ||
		list[1].Name != "b" || list[1].Config != `{"x":1}` {
		t.Fatalf("replace by name (case ignored): %v %+v", err, list)
	}
	if _, err = echoConfigUpsert(list, "E", "{}", now); err == nil || !strings.Contains(err.Error(), "remove") {
		t.Fatalf("a 5th was not refused with how to remove one: %v", err)
	}
	list, ok := echoConfigRemove(list, " c ")
	if !ok || len(list) != 3 || echoConfigNames(list) != "A, b, D" {
		t.Fatalf("remove: %v %s", ok, echoConfigNames(list))
	}
	if _, ok = echoConfigRemove(list, "zzz"); ok {
		t.Fatal("removed a config that is not there")
	}
	if echoConfigNames(nil) != "none" {
		t.Fatal("empty list name")
	}
}
