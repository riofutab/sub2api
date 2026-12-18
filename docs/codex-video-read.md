# 用 Responses 读取 MP4

客户端已有取帧能力时，可以继续使用 `execution: "client"`。开启服务端模式后，显式指定客户端执行的请求仍由客户端取帧。一次请求中不能混用两种模式。生成、编辑和续写视频仍使用各自的视频接口。

## 开启服务端取帧

在账号管理中编辑符合条件的 OpenAI OAuth 账号，将「Codex 视频读取桥接（video_read）」设为启用。也可以在渠道的 OpenAI 设置中开启，或在配置文件中设置 `gateway.codex_video_read_bridge_enabled: true`。账号设置优先，其次是渠道，最后是全局。全局默认关闭。

- 账号需要有 `chatgpt_account_id`，支持普通文本推理，且不走插件或自动透传。API Key、PAT、Agent Identity、影子账号和映射到 Spark 的模型不支持服务端取帧。配置了代理的账号仍使用该代理，代理不可用时会拒绝请求。
- 上传至网关的 MP4 最多 32 MiB，暂存在进程内存中 15 分钟。请使用同一把网关 API Key 上传、引用和删除。多实例部署需要按调用方保持会话亲和，进程重启会清空暂存。
- **执行服务端读取时，网关会把原视频发送给 OpenAI。** 请确认有权传输视频。删除接口仅清理网关暂存。一次请求可能调用多轮推理，按 token 计价时逐轮计算并汇总，已产生的用量在中途失败时仍可能计费。

## 调用示例

准备本地文件 `clip.mp4`。将 `SUB2API_BASE_URL` 设为不含 `/v1` 和结尾斜杠的网关地址，`SUB2API_API_KEY` 设为网关密钥。示例使用 Bash、curl 和 jq，模型名按分组权限调整。

```bash
(
  set -euo pipefail
  auth="Authorization: Bearer $SUB2API_API_KEY"
  file_id=$(curl -fsS "$SUB2API_BASE_URL/v1/files" -H "$auth" \
    -F 'purpose=user_data' -F 'file=@clip.mp4;type=video/mp4' | jq -er '.id')
  trap 'curl -fsS -X DELETE "$SUB2API_BASE_URL/v1/files/$file_id" -H "$auth" >/dev/null' EXIT

  jq -n --arg file "$file_id" '{
    model: "gpt-5.4",
    stream: false,
    tools: [{type: "video_read", execution: "server"}],
    input: [{
      type: "message", role: "user",
      content: [
        {type: "input_text", text: "按时间顺序描述视频画面。"},
        {type: "input_video_reference", execution: "server", file_id: $file}
      ]
    }]
  }' | curl -fsS "$SUB2API_BASE_URL/v1/responses" -H "$auth" \
    -H 'Content-Type: application/json' --data-binary @-
)
```

服务端模式只接受非流式请求，一个请求限一个已上传文件和一个 `video_read` 工具。上传返回 404 时先检查开关和分组。引用文件返回 404 时检查密钥、有效期及两次请求所在实例。收到 400 时检查两处 `execution` 和 `stream`，同时移除 `previous_response_id`、`conversation`、`tool_choice` 等不支持的字段。
