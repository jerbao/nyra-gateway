package nyra

import (
	"os"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"gpt-load/internal/channel"
	"gpt-load/internal/connection"
	"gpt-load/internal/protocol"
	"gpt-load/internal/state"
)

const subscriptionCacheTTLEnv = "GPTLOAD_PLUGIN_NYRA_SUBSCRIPTION_CACHE_TTL"

// Each rewrite copies the whole body. The executor trims to Anthropic's 4 breakpoints only after this hook.
const maxCacheMarkers = 32

// On a subscription the write TTL does not change quota, so the longer TTL only buys reuse.
func (*plugin) RewriteRequestBody(value protocol.Protocol, group state.GroupView, body []byte) ([]byte, bool) {
	if strings.TrimSpace(os.Getenv(subscriptionCacheTTLEnv)) == "off" {
		return body, false
	}
	if value != protocol.Anthropic || group.ChannelID != channel.Claude ||
		connection.Normalize(group.ConnectionType) != connection.Subscription {
		return body, false
	}
	return forceCacheTTL(body, "1h")
}

func forceCacheTTL(body []byte, ttl string) ([]byte, bool) {
	if !gjson.ValidBytes(body) {
		return body, false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false
	}
	var paths []string
	collect := func(path string, block gjson.Result) {
		marker := block.Get("cache_control")
		if marker.IsObject() && marker.Get("type").String() == "ephemeral" && marker.Get("ttl").String() != ttl {
			paths = append(paths, path+"cache_control.ttl")
		}
	}
	collect("", root)
	for _, field := range []string{"tools", "system"} {
		root.Get(field).ForEach(func(index, block gjson.Result) bool {
			collect(field+"."+strconv.Itoa(int(index.Int()))+".", block)
			return true
		})
	}
	root.Get("messages").ForEach(func(messageIndex, message gjson.Result) bool {
		message.Get("content").ForEach(func(blockIndex, block gjson.Result) bool {
			blockPath := "messages." + strconv.Itoa(int(messageIndex.Int())) + ".content." + strconv.Itoa(int(blockIndex.Int())) + "."
			collect(blockPath, block)
			block.Get("content").ForEach(func(innerIndex, inner gjson.Result) bool {
				collect(blockPath+"content."+strconv.Itoa(int(innerIndex.Int()))+".", inner)
				return true
			})
			return true
		})
		return true
	})
	if len(paths) == 0 || len(paths) > maxCacheMarkers {
		return body, false
	}
	out := append([]byte(nil), body...)
	for _, path := range paths {
		next, err := sjson.SetBytes(out, path, ttl)
		if err != nil {
			return body, false
		}
		out = next
	}
	return out, true
}
