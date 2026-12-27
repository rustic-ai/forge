package gateway

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/rustic-ai/forge/forge-go/protocol"
	"github.com/stretchr/testify/require"
)

func TestProxyMarshalOutgoingMessage_UsesDataEnvelope(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 12345
	msg.Format = "rustic_ai.core.guild.agent_ext.mixins.health.AgentsHealthReport"
	msg.Topics = protocol.TopicsFromString("user_system_notification:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{"guild_health":"ok","agents":{"a1":{"checkstatus":"ok"}}}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "healthReport", out["format"])
	require.NotNil(t, out["data"])
	require.Nil(t, out["payload"])

	data, ok := out["data"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "ok", data["guild_health"])
}

func TestProxyMarshalOutgoingMessage_ParticipantListUsesLegacyArrayShape(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 12346
	msg.Format = "rustic_ai.core.agents.utils.user_proxy_agent.ParticipantList"
	msg.Topics = protocol.TopicsFromString("user_system_notification:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{
		"participants": [
			{"id":"a1","name":"Echo Agent","type":"bot"},
			{"id":"upa-dummyuserid","name":"dummyuserid","type":"human"}
		]
	}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "participants", out["format"])

	data, ok := out["data"].([]interface{})
	require.True(t, ok)
	require.Len(t, data, 2)

	first, ok := data[0].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "a1", first["id"])
}

func TestProxyMarshalOutgoingMessage_ChatCompletionResponseToMarkdown(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 67890
	msg.Format = "rustic_ai.core.guild.agent_ext.depends.llm.models.ChatCompletionResponse"
	msg.Topics = protocol.TopicsFromString("user_notifications:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{"choices":[{"message":{"content":"hello world"}}]}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "MarkdownFormat", out["format"])

	data, ok := out["data"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "hello world", data["text"])
}

func TestProxyNormalizeIncomingEnvelope_ChatCompletionRequest(t *testing.T) {
	in := map[string]interface{}{
		"format": "chatCompletionRequest",
		"topic":  "echo_topic",
		"data": map[string]interface{}{
			"messages": []interface{}{
				map[string]interface{}{
					"role": "user",
					"content": []interface{}{
						map[string]interface{}{
							"type": "image_url",
							"image_url": map[string]interface{}{
								"name": "hello.png",
								"url":  "http://example.com/api/guilds/g1/files/hello.png",
							},
						},
					},
				},
			},
		},
	}

	out := proxyNormalizeIncomingEnvelope(in)
	require.Equal(t, "rustic_ai.core.guild.agent_ext.depends.llm.models.ChatCompletionRequest", out["format"])
	require.Equal(t, "echo_topic", out["topics"])
	require.NotNil(t, out["payload"])

	payload, ok := out["payload"].(map[string]interface{})
	require.True(t, ok)
	messages, ok := payload["messages"].([]interface{})
	require.True(t, ok)
	first, ok := messages[0].(map[string]interface{})
	require.True(t, ok)
	content, ok := first["content"].([]interface{})
	require.True(t, ok)
	part, ok := content[0].(map[string]interface{})
	require.True(t, ok)
	imageURL, ok := part["image_url"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "hello.png", imageURL["url"])
}

func TestProxyMarshalOutgoingMessage_ChatCompletionRequest_DataMessagesParity(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 24680
	msg.Format = "rustic_ai.core.guild.agent_ext.depends.llm.models.ChatCompletionRequest"
	msg.Topics = protocol.TopicsFromString("user_notifications:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{
		"data": {
			"messages": [
				{
					"role": "user",
					"content": [
						{
							"type": "image_url",
							"image_url": {
								"url": "http://backend/api/guilds/g1/files/hello.png"
							}
						}
					]
				}
			]
		}
	}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "ChatCompletionRequest", out["format"])

	data, ok := out["data"].(map[string]interface{})
	require.True(t, ok)
	msgs, ok := data["messages"].([]interface{})
	require.True(t, ok)
	first, ok := msgs[0].(map[string]interface{})
	require.True(t, ok)
	content, ok := first["content"].([]interface{})
	require.True(t, ok)
	part, ok := content[0].(map[string]interface{})
	require.True(t, ok)
	imageURL, ok := part["image_url"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(
		t,
		"http://localhost:3001/rustic/api/guilds/g1/files//api/guilds/g1/files/hello.png",
		imageURL["url"],
	)
}

func TestProxyMarshalOutgoingMessage_CanvasMediaLinkRemovesLegacyURLFields(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 30001
	msg.Format = "rustic_ai.core.ui_protocol.types.CanvasFormat"
	msg.Topics = protocol.TopicsFromString("user_notifications:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{
		"component": "rustic_ai.core.ui_protocol.types.ImageFormat",
		"mediaLink": {"url": "asset.png"},
		"url": "stale-url",
		"src": "stale-src",
		"title": "Card"
	}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "CanvasFormat", out["format"])

	data, ok := out["data"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "ImageFormat", data["component"])
	require.Equal(t, "Card", data["title"])
	require.Equal(t, "http://localhost:3001/rustic/api/guilds/g1/files/asset.png", data["src"])
	_, hasURL := data["url"]
	require.False(t, hasURL)
	_, hasMediaLink := data["mediaLink"]
	require.False(t, hasMediaLink)
}

func TestProxyMarshalOutgoingMessage_VegaLitePreservesQualifiedFormat(t *testing.T) {
	msg := protocol.NewMessage()
	msg.ID = 30002
	msg.Format = "rustic_ai.core.ui_protocol.types.VegaLiteFormat"
	msg.Topics = protocol.TopicsFromString("user_notifications:dummyuserid")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(`{"spec":{"data":{"url":"chart.csv"}}}`)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "rustic_ai.core.ui_protocol.types.VegaLiteFormat", out["format"])
	data, ok := out["data"].(map[string]interface{})
	require.True(t, ok)
	spec, ok := data["spec"].(map[string]interface{})
	require.True(t, ok)
	d, ok := spec["data"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "http://localhost:3001/rustic/api/guilds/g1/files/chart.csv", d["url"])
}

func TestProxyBaseOrigin_EnvOverrideThenFallbackHost(t *testing.T) {
	t.Setenv("FORGE_RUSTIC_THIS_SERVER", "https://proxy.example.net/rustic")
	req := httptest.NewRequest("GET", "http://localhost/rustic/ws/abc/usercomms", nil)
	req.Host = "localhost:3001"
	require.Equal(t, "https://proxy.example.net", ProxyBaseOrigin(req))

	t.Setenv("FORGE_RUSTIC_THIS_SERVER", " ")
	require.Equal(t, "http://localhost:3001", ProxyBaseOrigin(req))
}

func TestStopGuildRequestAliasExpands(t *testing.T) {
	const stopFmt = "rustic_ai.core.agents.system.models.StopGuildRequest"
	require.Equal(t, stopFmt, proxyNormalizeIncomingFormat("stopGuildRequest"))
	require.Equal(t, stopFmt, normalizeIncomingFormat("stopGuildRequest"))
}

// The manager's activity map reaches Studio as agentActivity with its data unchanged
// (launch-verdicts-and-agent-status.md, "How the manager publishes it").
func TestProxyMarshalOutgoingMessage_AgentActivityUpdatePassesDataUnchanged(t *testing.T) {
	payload := `{"activity":{"agent-1":{"kind":"working","since":"2026-12-14T10:00:00.123Z","reason":null},` +
		`"agent-2":{"kind":"waiting_for_user","since":"2026-12-14T09:59:00Z","reason":"Solve it in the Chrome window to continue."},` +
		`"agent-3":{"kind":"idle","since":"2026-12-14T09:58:00Z","reason":null}},` +
		`"generated_at":"2026-12-14T10:00:01.000Z"}`
	msg := protocol.NewMessage()
	msg.ID = 12347
	msg.Format = agentActivityUpdateFmt
	msg.Topics = protocol.TopicsFromString(guildActivityTopic)
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(payload)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "agentActivity", out["format"])
	require.Nil(t, out["payload"])

	var want interface{}
	require.NoError(t, json.Unmarshal([]byte(payload), &want))
	require.Equal(t, want, out["data"])
}

func TestProxyMarshalOutgoingMessage_PresentationAndIsErrorOnlyWhenSet(t *testing.T) {
	shape := func(msg protocol.Message) map[string]interface{} {
		t.Helper()
		raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
		require.NoError(t, err)
		var out map[string]interface{}
		require.NoError(t, json.Unmarshal(raw, &out))
		return out
	}

	plain := protocol.NewMessage()
	plain.ID = 1
	plain.Format = "Text"
	plain.Payload = json.RawMessage(`{"text":"answer"}`)
	out := shape(plain)
	require.NotContains(t, out, "presentation")
	require.NotContains(t, out, "isError")

	step := protocol.PresentationStep
	marked := plain
	marked.Presentation = &step
	marked.IsErrorMessage = true
	out = shape(marked)
	require.Equal(t, "step", out["presentation"])
	require.Equal(t, true, out["isError"])
}

// A layout holds other formats as parts. Studio shows each part from the data the app sent, so the
// layout, its part updates and the answers to its parts must reach the other side exactly as sent.
func TestProxyMarshalOutgoingMessage_LayoutPassesDataUnchanged(t *testing.T) {
	payload := `{"updateId":"pump-7","title":"Pump 7","arrangement":"columns","widths":[2,1],"parts":[` +
		`{"id":"pressure","format":"VegaLiteFormat","data":{"title":"Pressure","spec":{"mark":"line","data":{"values":[{"t":1,"bar":4.1}]}}}},` +
		`{"id":"signals","format":"LayoutFormat","data":{"arrangement":"stack","parts":[` +
		`{"id":"alarms","format":"TableFormat","data":{"data":[{"alarm":"Pressure above 4 bar"}]}},{"id":"kept"}]}},` +
		`{"id":"stop-1","format":"QuestionFormat","data":{"options":["Stop the pump","Keep it running"]}}]}`
	msg := protocol.NewMessage()
	msg.ID = 12348
	msg.Format = "updateLayoutFormat"
	msg.Topics = protocol.TopicsFromString("user_notifications:user-1")
	msg.Priority = int(protocol.PriorityNormal)
	msg.Payload = json.RawMessage(payload)

	raw, err := proxyMarshalOutgoingMessage(msg, "g1", "http://localhost:3001")
	require.NoError(t, err)

	var out map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, "updateLayoutFormat", out["format"])

	var want interface{}
	require.NoError(t, json.Unmarshal([]byte(payload), &want))
	require.Equal(t, want, out["data"])
}

func TestProxyNormalizeIncomingEnvelope_LayoutAnswerKeepsItsLayoutAndPart(t *testing.T) {
	for _, format := range []string{"questionResponse", "formResponse"} {
		out := proxyNormalizeIncomingEnvelope(map[string]interface{}{
			"format": format,
			"data":   map[string]interface{}{"inReplyTo": "pump-7", "partId": "stop-1", "data": "Stop the pump"},
		})

		data, ok := out["payload"].(map[string]interface{})
		require.True(t, ok, format)
		require.Equal(t, "pump-7", data["inReplyTo"], format)
		require.Equal(t, "stop-1", data["partId"], format)
		require.Equal(t, "Stop the pump", data["data"], format)
	}
}
