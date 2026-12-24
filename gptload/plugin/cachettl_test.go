package nyra

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gpt-load/internal/channel"
	"gpt-load/internal/connection"
	"gpt-load/internal/protocol"
	"gpt-load/internal/state"
)

const ttlBody5m = `{
 "model":"claude",
 "cache_control":{"type":"ephemeral","ttl":"5m"},
 "tools":[{"name":"a","cache_control":{"type":"ephemeral","ttl":"5m"}},{"name":"b"}],
 "system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"5m"}}],
 "messages":[{"role":"user","content":[
   {"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"5m"}},
   {"type":"text","text":"y"}]}]}`

func subGroup() state.GroupView {
	return state.GroupView{ChannelID: channel.Claude, ConnectionType: connection.Subscription}
}

func decode(t *testing.T, b []byte) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("json: %v: %s", err, b)
	}
	return v
}

func TestCacheTTLForcesOneHourOnAllMarkers(t *testing.T) {
	in := []byte(ttlBody5m)
	orig := append([]byte(nil), in...)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if !changed {
		t.Fatal("changed = false")
	}
	want := `{
 "model":"claude",
 "cache_control":{"type":"ephemeral","ttl":"1h"},
 "tools":[{"name":"a","cache_control":{"type":"ephemeral","ttl":"1h"}},{"name":"b"}],
 "system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"1h"}}],
 "messages":[{"role":"user","content":[
   {"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}},
   {"type":"text","text":"y"}]}]}`
	if !reflect.DeepEqual(decode(t, out), decode(t, []byte(want))) {
		t.Fatalf("out = %s", out)
	}
	if !bytes.Equal(in, orig) {
		t.Fatal("input slice was modified")
	}
}

func TestCacheTTLAddsMissingTTL(t *testing.T) {
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(),
		[]byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral"}}]}`))
	want := `{"system":[{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`
	if !changed || !reflect.DeepEqual(decode(t, out), decode(t, []byte(want))) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLAlreadyOneHourReturnsSameSlice(t *testing.T) {
	in := []byte(`{"tools":[{"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || &out[0] != &in[0] || len(out) != len(in) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLUntouchedCases(t *testing.T) {
	cases := []struct {
		name  string
		proto protocol.Protocol
		group state.GroupView
		env   string
	}{
		{"api_key", protocol.Anthropic, state.GroupView{ChannelID: channel.Claude, ConnectionType: connection.APIKey}, ""},
		{"empty connection", protocol.Anthropic, state.GroupView{ChannelID: channel.Claude}, ""},
		{"other channel", protocol.Anthropic, state.GroupView{ChannelID: channel.Codex, ConnectionType: connection.Subscription}, ""},
		{"openai protocol", protocol.OpenAICompletions, subGroup(), ""},
		{"env off", protocol.Anthropic, subGroup(), "off"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(subscriptionCacheTTLEnv, c.env)
			in := []byte(ttlBody5m)
			orig := append([]byte(nil), in...)
			out, changed := (&plugin{}).RewriteRequestBody(c.proto, c.group, in)
			if changed || !bytes.Equal(out, orig) || !bytes.Equal(in, orig) {
				t.Fatalf("changed=%v out=%s", changed, out)
			}
		})
	}
}

func TestCacheTTLInvalidBodyDoesNotPanic(t *testing.T) {
	for _, body := range []string{``, `{`, `not json`, `[]`, `"s"`, `null`, `42`, `[{"cache_control":{"type":"ephemeral"}}]`} {
		in := []byte(body)
		out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
		if changed || !bytes.Equal(out, []byte(body)) {
			t.Fatalf("body %q: changed=%v out=%s", body, changed, out)
		}
	}
}

func TestCacheTTLStringSystemAndContentUntouched(t *testing.T) {
	in := []byte(`{"system":"plain","messages":[{"role":"user","content":"hi"}]}`)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || !bytes.Equal(out, in) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLToolResultContentArray(t *testing.T) {
	in := []byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"r","cache_control":{"type":"ephemeral","ttl":"5m"}}]}]}]}`)
	orig := append([]byte(nil), in...)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	want := `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"r","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}]}`
	if !changed || !reflect.DeepEqual(decode(t, out), decode(t, []byte(want))) || !bytes.Equal(in, orig) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLToolResultContentStringUntouched(t *testing.T) {
	in := []byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"plain"}]}]}`)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || !bytes.Equal(out, in) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLEnvOffWithSpacesUntouched(t *testing.T) {
	t.Setenv(subscriptionCacheTTLEnv, " off ")
	in := []byte(ttlBody5m)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || !bytes.Equal(out, []byte(ttlBody5m)) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func markerBody(ttls ...string) []byte {
	blocks := make([]string, len(ttls))
	for i, ttl := range ttls {
		blocks[i] = `{"type":"text","text":"s","cache_control":{"type":"ephemeral","ttl":"` + ttl + `"}}`
	}
	return []byte(`{"system":[` + strings.Join(blocks, ",") + `]}`)
}

func repeatTTL(ttl string, n int) []string {
	return strings.Fields(strings.Repeat(ttl+" ", n))
}

func TestCacheTTLRewritesUpToMaxMarkers(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
	}{
		{"four to rewrite", markerBody("5m", "5m", "5m", "5m")},
		{"five markers, one already 1h", markerBody("1h", "5m", "5m", "5m", "5m")},
		{"five to rewrite", markerBody(repeatTTL("5m", 5)...)},
		{"32 to rewrite", markerBody(repeatTTL("5m", 32)...)},
		{"33 markers, one already 1h", markerBody(append(repeatTTL("5m", 32), "1h")...)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), c.in)
			want := bytes.ReplaceAll(c.in, []byte(`"5m"`), []byte(`"1h"`))
			if !changed || !reflect.DeepEqual(decode(t, out), decode(t, want)) {
				t.Fatalf("changed=%v out=%s", changed, out)
			}
		})
	}
}

func TestCacheTTLOverMaxMarkersUntouched(t *testing.T) {
	in := markerBody(repeatTTL("5m", 33)...)
	orig := append([]byte(nil), in...)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || !bytes.Equal(out, orig) || !bytes.Equal(in, orig) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}

func TestCacheTTLIgnoresNonEphemeralMarker(t *testing.T) {
	in := []byte(`{"system":[{"type":"text","text":"s","cache_control":{"type":"persistent","ttl":"5m"}}]}`)
	out, changed := (&plugin{}).RewriteRequestBody(protocol.Anthropic, subGroup(), in)
	if changed || !bytes.Equal(out, in) {
		t.Fatalf("changed=%v out=%s", changed, out)
	}
}
