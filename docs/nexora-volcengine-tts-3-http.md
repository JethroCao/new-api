# 火山语音合成大模型 3.0 原生 HTTP 接入技术文档

> 目标：在 Nexora 网关直接暴露火山「语音合成大模型 3.0」的原生 HTTP 接口，不做 OpenAI `/v1/audio/speech` 兼容映射，暂不接入 WebSocket 双向流式接口。
>
> 结论：**只做原生 HTTP。走 Go Adapter 层（`relay/channel/volcengine`），新增原生路由与 RelayMode；不走插件，不保留 OpenAI 兼容端点。**

---

## 1. 为什么不做 OpenAI 兼容

OpenAI `/v1/audio/speech` 只有 `model / input / voice / response_format / speed / instructions / stream_format`，而 3.0 的 `ssml`、`language_code`、`pitch/volume`、`pronunciation_dictionary`、`session_id`、`watermark` 等参数没有承载位置；响应侧的 `session_id`、`alignment`（字幕时间戳）、`final.reason` 同样没有出口。

做映射必然产生「透不出去」的信息。既然调用方都是自有服务，直接把 3.0 协议原样暴露更简单、更完整，也不需要维护一份映射说明。

---

## 2. 对外接口

```
POST /volcengine/v1/text-to-speech/:model/:voice_id/streaming
Authorization: Bearer <Nexora 网关 token>
Content-Type: application/json
```

- `:model`：网关侧模型名（如 `doubao-seed-tts-3.0`），用于渠道选择、计费与日志，不能使用 `*-voice-clone` / `*-voice-query` / `*-voice-design` 等音色管理模型名；
- `:voice_id`：3.0 音色 ID，原样进入上游路径；
- 请求体、响应体都是 3.0 原生格式，网关保留原字段结构与顺序，仅同步校验或补全 `model_id`。

### 2.1 请求体（原样透传）

字段与火山文档一致：`text` / `ssml`（二选一，`text` ≤ 10000 字符；`ssml` 原始标记 ≤ 30000 字符且解析后的发声文本 ≤ 10000 字符）、`model_id`、`language_code`、`output_format{format,sample_rate,bit_rate}`、`voice_settings{speed,volume,pitch,instructions,...}`、`enable_subtitle`、`pronunciation_dictionary`、`session_id`、`watermark`、`text_normalization`、`enable_markdown_filter`、`silence_duration` 等。

网关只做三件事：

1. 若请求体没有 `model_id` 或为空，用 `ojson` / `SetJSONMember` 补成渠道映射后的上游模型名；若显式传入了 `model_id`，拒绝重复同名键并校验其匹配请求模型或映射后的上游模型名（防止低价 `:model` 或重复键走私高价 `model_id`），在存在渠道映射时统一替换为上游模型名；
2. 校验 `text`/`ssml` 至少一个、互斥且无重复同名键，拒绝纯空白 `text`；`ssml` 通过标准 XML 解析提取实际发声文本（支持 `<sub alias="...">` 别名替换与实体解码，拒绝畸形标签、XML 指令和无发声文本的空标签）；
3. 在入口统一按计费字符规则计算 `NativeBillingChars`，同时用于预扣费与最终结算（见第 5 节）。

### 2.2 响应（原样透传）

`200 OK`，`Content-Type: text/plain; charset=utf-8`，JSONL 事件流：

| 事件 | 处理 |
|---|---|
| `ready` | 在首个 `audio` 块到达时连同音频块一并原样写出 |
| `audio` | 原样逐行透传并立即 `Flush`（base64 音频片段） |
| `alignment` | 原样透传（字幕时间戳） |
| `final` | 原样透传，流结束 |

流式安全与计费一致性处理：
- 若上游在产出任何 `audio` 事件之前返回错误事件（`event: "error"`、`BaseResp.StatusCode != 0`、异常 `final.reason` 或空流），网关不会写出 `200 OK` 流，客户端参数类错误返回 `400` 并全额退还预扣费，限流（`429`）与上游 5xx 错误自动切换备用渠道重试；
- 一旦上游已产出 `audio` 数据并写出到客户端（同时记录首包响应时间 `FirstResponseTime`）：
  - 若**客户端提前断开连接**，网关关闭上游连接并按本次请求的完整计费字符数正常结算，防止收完音频断连逃单；
  - 若**上游中途断流、返回 `error` 事件、异常 `final.reason` 或未返回 `final` 提前截断**（客户端仍在线），网关标记 `SkipRetry` 禁止触发二次渠道重试（避免多段 JSONL 拼接串流），也不向 `text/plain` 流末尾追加 OpenAI 错误 JSON，同时全额退回本次中断合成的预扣额度。

### 2.3 音色管理接口

合成之外，3.0 还提供音色注册（复刻）、音色查询、音色设计三个同步 JSON 接口。它们与合成共用同一个渠道、同一把 `X-Api-Key`：

| 能力 | 对外路径 | 模型命名要求 | 上游路径 |
|---|---|---|---|
| 音色注册（复刻） | `POST /volcengine/v1/tts/:model/voice-clone` | 必须以 `voice-clone`（或 `voice_clone`）结尾 | `POST /api/v3/tts/voice_clone` |
| 音色查询 | `POST /volcengine/v1/tts/:model/voice-query` | 必须以 `voice-query`（或 `voice_query`）结尾 | `POST /api/v3/tts/get_voice` |
| 音色设计 | `POST /volcengine/v1/tts/:model/voice-design` | 必须以 `voice-design`（或 `voice_design`）结尾 | `POST /api/v3/tts/voice_design` |

- 请求体、响应体都是 JSON，原样透传；
- 模型双向隔离：每个端点强制校验模型后缀，禁止拿按字符计费的合成模型或免费的 `voice-query` 模型去调用 `voice-clone` / `voice-design`；
- 计费与火山一致：
  - `voice-clone` 按 `extra_params.demo_text` 的字符数计费（声音复刻 2.0，1 个汉字算 1 个字符，3 元/万字符）；重复的 `extra_params` / `demo_text` 键会被拒绝，避免用第二个键少报试听文本；不传 `demo_text` 则不收费；误配成按次固定价会以 `400 model_price_error` 拦截；
  - `voice-query` / `voice-design` 接口本身免费，必须配置 `tier("request", fixed(0))`，配置非零价格会被拦截；
  - 后付费音色槽位费 138 元/音色在**首次成功合成**时收取；网关通过 `volcengine_tts_voices` 表记录经网关创建的**后付费**音色（仅 `speaker_id=custom_speaker_id` 的音色注册请求），首次合成时原子认领并加收，合成失败释放认领、下一次成功合成再收；音色设计只使用账号下已购买的预付费音色槽位，不记录、不重复收取槽位费；直连火山控制台创建、未经网关的音色无法识别，不收取（需在业务侧确认）；
- 错误免扣费：若上游以 HTTP 200 返回业务错误（`X-Api-Status-Code`、`BaseResp.StatusCode`、`error` 或非零 `code`），网关识别为失败并退还预扣额度；首次合成失败同样退还槽位费认领。

---

## 3. 请求链路

```
router/relay-router.go
  POST /volcengine/v1/text-to-speech/:model/:voice_id/streaming
    └→ middleware.RouteTag / SystemPerformanceCheck / TokenAuth
    └→ middleware.ModelRequestRateLimit
    └→ middleware.Distribute
         └→ getModelRequest: 从路径参数取 model，设置 RelayMode = RelayModeAudioSpeechNative
    └→ controller.Relay(c, types.RelayFormatOpenAIAudio)
         └→ helper.GetAndValidAudioRequest：校验模型后缀、解析 text/ssml、计算 NativeBillingChars
         └→ GenRelayInfo：RelayMode 由 Path2RelayMode 识别，IsStream = true
         └→ relay.PrepareRequestBilling：预扣 NativeBillingChars（音色接口校验按次固定定价）
         └→ relay.AudioHelper
              ├→ adaptor.ConvertAudioRequest：校验/补全 model_id 并原样返回请求体
              ├→ adaptor.GetRequestURL：拼接 3.0 路径
              ├→ adaptor.SetupRequestHeader：X-Api-Key + X-Request-Id / X-Api-Request-Id
              ├→ adaptor.DoRequest：普通 HTTP
              └→ adaptor.DoResponse：透传 JSONL + 返回字符 usage
         └→ PostTextConsumeQuota
```

复用 `RelayFormatOpenAIAudio`，只新增原生 `RelayMode`，避免改动 `relaykit/types` 的公共枚举。

---

## 4. 计费口径

| 字符类别 | 计费 |
|---|---|
| 汉字（含日文汉字） | 2 |
| 英文字母、希腊字母、日文假名 | 1 |
| 标点、符号、空格、回车、行内控制标签字符 | 1（标签内汉字仍按 2） |

示例：`你好，world!` = 11 计费字符；`<speak><sub alias="人工智能">AI</sub></speak>` = 45 计费字符（SSML 标签按普通字符计费）。

网关线上为人民币计价，且人民币与计费表达式中的美元单位按 **1:1** 换算，因此表达式里的数字就是「元/百万计费字符」：

| 接口 | 火山刊例价 | 表达式 |
|---|---|---|
| 合成（TTS 3.0） | 后付费 1.5 元/万字符 = 150 元/百万字符 | `tier("base", p * 150)`，`p` = 计费字符 |
| 音色注册（试听） | 声音复刻 2.0：3 元/万字符 = 300 元/百万字符（1 汉字 = 1 字符） | `tier("base", p * 300)`，`p` = `demo_text` 字符数 |
| 音色查询 / 音色设计 | 免费 | `tier("request", fixed(0))` |
| 音色槽位（后付费） | 138 元/音色，首次合成时收 | 首次成功合成时额外计入 `138 * QuotaPerUnit * 分组倍率` |

按资源包口径（1.47 元/万字符）可改为 `p * 147`；当前采用后付费刊例价。

---

## 5. 代码改动清单

| 文件 | 改动 |
|---|---|
| `relaykit/dto/audio.go` | `AudioRequest` 增加 `VoiceID`、`NativeBody`、`NativeBillingChars`（`json:"-"`），`IsStream` 识别原生合成请求 |
| `relay/common/volcengine_tts3.go` | 新增：TTS 3.0 计费字符统计、音色注册 `demo_text` 计费字符统计、SSML 发声文本提取（含 `<sub alias>`，允许 XML 声明与常用实体）、端点模型后缀隔离校验、槽位费单价常量 |
| `relay/constant/relay_mode.go` | 新增 `RelayModeAudioSpeechNative` 与 `RelayModeVolcTT3Voice*`；`Path2RelayMode` 识别原生路径 |
| `middleware/distributor.go` | `getModelRequest` 从路径参数取 `model`，设置原生 RelayMode |
| `relay/helper/valid_request.go` | `GetAndValidAudioRequest` 增加原生合成与音色管理校验分支 |
| `service/token_counter.go` | `CountRequestToken` 在 `RelayModeAudioSpeechNative` 下直接返回 `NativeBillingChars`，保证预扣与结算一致 |
| `relay/request_billing.go` | 合成/音色注册强制按字符定价，查询/设计强制免费；首次合成认领槽位费并计入预扣，失败释放 |
| `service/text_quota.go` | 结算时把槽位费计入最终额度，避免被预扣/结算差额退回，并写入消费日志 `other.volcengine_voice_slot_fee` |
| `model/volcengine_tts_voice.go`、`model/main.go` | 新增 `volcengine_tts_voices` 表（channel_id + speaker_id 唯一）记录后付费音色激活状态，并加入 AutoMigrate |
| `relay/audio_handler.go` | 后付费音色注册成功后记录网关创建的音色，供首次合成收取槽位费；音色设计使用已购买的预付费音色，不记录 |
| `relay/channel/volcengine/tts_v3_native.go` | 新增：URL、请求头、`model_id` 校验与注入、音前错误拦截、客户端断连结算与防串流 JSONL 透传 |
| `relay/channel/volcengine/tts_v3_json.go` | 新增：音色注册/查询/设计的上游路径、HTTP 200 业务错误识别与 JSON 透传、后付费音色注册记录；错误码分类覆盖 8 位 5 开头服务端错误与并发超限 |
| `relay/channel/volcengine/adaptor.go` | `ConvertAudioRequest` / `GetRequestURL` / `SetupRequestHeader` / `DoRequest` / `DoResponse` 增加原生分支 |
| `controller/relay.go` | 原生模式走 `AudioHelper`；非 SSE 响应头写出后中断时不再向响应流末尾追加错误 JSON |
| `router/relay-router.go` | 新增 `/volcengine` 路由组 |
| `pkg/jsplugin/host.go`、`pluginkit/host.go` | 注册 `/volcengine` 保留路由命名空间与保留插件 key |
| `relay/channel/volcengine/tts_v3_native_test.go`、`router/relay_router_test.go` | 单元与端到端路由/计费/断连/防套利回归测试 |

---

## 6. 参考

- [语音合成大模型 3.0 概述](https://docs.volcengine.com/docs/6561/2850776)
- [单向流式语音合成（HTTP）](https://docs.volcengine.com/docs/6561/2850788)
