/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/

// Compiled-in guide document for the gateway routing YAML config.
// Shown read-only in the reader dialog; a copy-to-clipboard button lets
// operators take the content out to edit elsewhere (the YAML config itself
// is the editable artifact, not this guide).

export const GATEWAY_CONFIG_GUIDE = `# 网关路由配置指南

这份文档对应「网关路由配置 → YAML 配置」页面的五个分栏标签。每一节讲清楚一类配置：**它是什么、什么时候用、每个字段怎么配、背后是怎么工作的**。

配置通过 **Save & Apply** 保存后立即生效（写入 DB option + /data/gateway-routing.yaml，并原子替换内存中的配置对象，无需重启）。

---

## 1. llm_gateway — 路由与分组

### 功能与使用场景

策略组的集合，key 是组名（默认必须有一个 \`default\` 组）。中间件按请求挑选命中的组（不命中则跳过网关路由，走 new-api 原生渠道分发）。适用于：不同业务线/客户端走不同的超时、限流、亲和、重试策略。

### 工作原理

\`GatewayStrategyMiddleware\` 在每个 relay 请求进入时执行：

1. 选组 → 识别客户端/任务 → 解析合并后的有效策略
2. 若亲和命中：直接锁定绑定的渠道+模型
3. 否则：按 provider.order 构建候选链 → 会话均衡打散同优先级 → 选首个不在熔断冷却中的候选
4. 锁定渠道 ID 到 gin context，改写请求体 model 为实际模型名，交给原有 distributor 执行

只有 **Intelligent Routing** 总开关（Feature Toggles 里）打开时中间件才生效；组内 \`enabled: false\` 同样跳过。

### 字段速查

\`\`\`yaml
llm_gateway:
  default:
    version: v1
    enabled: true
    llmCommon:
      timeout:
        connectTimeout: 5        # 秒，上游连接超时
        readTimeout: 300         # 秒，读取超时
        streamIdleTimeout: 120   # 秒，流式响应空闲超时
      rateLimiting:
        enabled: false
        concurrency: 10
        windowRate: "1h-100"     # 1 小时 100 次
        overLimitStrategy: queue # queue | downgrade | reject
        queueTimeout: 30         # 秒，排队等待时长
      providerRetry:
        enabled: true
        model:
          maxRetries: 2
          backoffIntervals: [1, 2]   # 启用重试时必须非空，否则校验失败
          retryableStatusCodes: [429, 502, 503]
          nonRetryableStatusCodes: [400, 401, 403]
          retryOnTimeout: false
          retryByKey: true       # 多 key 时换 key 重试
        provider:
          switchDelay: 2         # 秒，切 provider 前的延迟
          cooldownPeriod: 300    # 秒，provider 熔断冷却
          failureThreshold: 3
          failureWindow: 60      # 秒
        global:
          maxTotalRetries: 5
          maxTotalTimeout: 600   # 秒
    affinity: …          # 见下
    routing: …           # 见下
    log:
      client_id:         # 友好客户端名 → User-Agent 通配模式（子串匹配）
        Claude-Desktop: "Claude/*Chrome"
    client:              # 按 clientId 覆盖亲和/provider 顺序
      some-agent:
        affinity: …
        "zen.order": 1   # 子键 "xxx.order" 解析为 provider 顺序覆盖
\`\`\`

**routing（模型选择）**

\`\`\`yaml
routing:
  modelSelection:
    strategy: priority   # priority | cost；cost 时免费候选优先
  modelAliases:          # 请求名 → 实际模型名（字符串或数组）
    gpt4: glm-5.3
  modelCapabilities:     # auto-<capability> 虚拟模型的能力映射
    coding: [glm-5.3, deepseek-v4]
\`\`\`

请求 \`auto-coding\` 时，先查 \`modelCapabilities.coding\` 列表，再退化为模型组 tag 匹配。\`auto\` 匹配一切，\`auto-free\` 只匹配带 free tag 的模型组。

**affinity（会话亲和）**

\`\`\`yaml
affinity:
  enabled: true
  clientIdentification:      # 客户端识别规则（按 priority 排序）
    - source: header         # header | userAgent | token
      key: X-Client-Id
      priority: 1
    - source: userAgent
      priority: 2
      patterns:              # UA 正则 → clientId
        - pattern: "Claude.*"
          clientId: claude-desktop
  taskIdentification:        # 任务/会话识别
    - source: header         # header | body
      key: X-Task-Id
      priority: 1
    - source: body
      fields: [session_id, conversation_id]
      priority: 2
  binding:
    ttl: 3600            # 秒；enabled 时必须 > 0，否则校验失败
    maxTTL: 86400        # 秒
    extendOnAccess: true # 访问时续期（不超过 maxTTL）
    storage: memory      # memory（redis 预留）
    keyPattern: ""
  failover:
    enable: true
    breakAfterTimeout: 10   # 秒
    priority: sameModel     # sameModel | sameProvider
    notifyClient: true
    notifyHeader: X-Affinity-Broken
\`\`\`

亲和绑定的粒度是 (clientId, taskId) → (provider, key, model)。命中则后续同任务请求固定打到同一渠道同一 key；绑定破裂后按 failover 策略切走。绑定的模型/渠道在渠道页改动后，可通过渠道 → YAML 的反向同步保持一致。

---

## 2. model_name_mapping — 模型映射

### 功能与使用场景

全局有序的 "模式: 替换" 规则表，在**网关路由之前**把请求体 model 字段改写成可路由的模型名。典型场景：客户端发 Claude 家族名（Sonnet-4、Opus-4），实际路由到本地模型，无需每渠道配 model_mapping。

### 工作原理

- **不受 Intelligent Routing 开关控制** —— 它是 new-api 全局能力，只要规则存在就生效（ModelNameMappingMiddleware 注册在网关策略中间件之前）。
- 规则**按列表顺序**逐条匹配，**首条命中即替换**，未命中继续往下。
- 以 \`*\` 结尾的模式做**前缀匹配**（区分大小写，\`Sonnet*\` 匹配 \`Sonnet-4\`）；其余为精确匹配。
- 字段缺省（YAML 里没有）或设为空列表 \`[]\` 时**不做任何映射**。示例：

\`\`\`yaml
model_name_mapping:
  - "Opus*: glm-5.3"
  - "Sonnet*: ali_glm-5.2"
  - "Haiku*: auto-free-height"
\`\`\`

### 推理档位（effort）

替换值里每个模型名可以带一对括号声明推理档位：

\`\`\`yaml
model_name_mapping:
  - 'agent-coder: hw_glm-5.3(high),glm-5.3-flash'
  - 'agent-searcher: [01-08]night-model(low),day-model'
\`\`\`

- 括号只认 \`none\` / \`minimal\` / \`low\` / \`medium\` / \`high\` / \`xhigh\` / \`max\`，写错在保存时报错，不会带着括号去路由。
- 档位**逐条目生效**：上例只有 \`hw_glm-5.3\` 按 high 发往上游，failover 到 \`glm-5.3-flash\` 时不带档位。可与时间窗组合。
- 配了档位就**覆盖客户端自带的推理字段**（\`reasoning_effort\` / \`thinking\` 等）；不写括号、且模型没有内置默认档位时，保持 agent 自己的默认。
- 内置默认档位：\`deepseek-v4.1-flash\` → \`max\`（直接请求该模型时同样生效）。
- 渠道开启「透传请求体」或全局透传时档位**不生效**（透传保证 body 逐字节不变）。
- 渠道 \`param_override\` 里若显式设置了 \`reasoning_effort\` / \`reasoning\` / \`thinking\`，它在出站前最后一步应用，**优先于档位**。

### 注意

规则必须写成一条字符串 \`"pattern: replacement"\`，以第一个冒号切分，两边都非空，否则保存校验报错。

---

## 3. providers — 提供商

### 功能与使用场景

上游提供商清单。每个 provider 在保存时**正向同步**为一条同名 new-api 渠道（tag=llm_gateway），同步 key/models/分组/状态/优先级/类型。这是 YAML 与渠道页的双向桥梁：

- **正向**：Save Config → 按渠道名匹配 → 不存在则创建，存在则覆盖 key、models、group、status、baseURL、priority
- **反向**：渠道页增删改 → 自动改写 YAML 里对应 provider（YAML 以 yaml.v3 节点树原位补丁，不跑正向钩子，避免互相覆盖）
- 渠道页删除 provider 对应渠道时，YAML 里该项同步移除

### 字段速查

\`\`\`yaml
providers:
  zhipu:
    name: 智谱          # 渠道名（同步与反向同步的匹配键），必填
    url: https://open.bigmodel.cn   # 上游 base_url，必填
    key: "sk-xxx"       # 逗号分隔多 key，必填；含逗号的 key 用 CSV 引号包裹
    channelType: 26     # new-api 渠道类型常量（1=OpenAI、17=Ali、26=Zhipu_v4…）
    order: 10           # 候选链顺序，小的在前；同时映射为渠道 priority
    enabled: true       # false 时同步后的渠道被禁用
    tags: [backup]
    rateLimiting: …     # 同 llmCommon.rateLimiting，覆盖组默认
    timeout: …          # 同 llmCommon.timeout，覆盖组默认
    models:             # 模型组列表
      - name: free      # 组名，必填
        model: "glm-5.3-flash,glm-5.2-air"  # 逗号分隔，靠前的优先
        order: 1        # 组内排序，必须为正整数
        enabled: true
        tags: [free]    # 带 free tag 的组被视为免费候选
\`\`\`

### 工作原理

\`BuildCandidates\` 按 provider.order 升序遍历（同 order 按 key 字典序），跳过禁用/冷却中的 provider；组内按 order 排序后逐模型与请求名匹配（精确、别名、auto-* 能力、tag），命中即进候选链。最终顺序：cost 策略或请求带 prefer_free 时免费优先，其余按 effective order；client 覆盖（\`"xxx.order": n\`）可改写单个 provider 的顺序。

**注意**：渠道页手动改 key 会在下一次 Save Config 时被 YAML 正向同步覆盖 —— 改渠道要同步改 YAML（反向同步已自动做）；删模型必须先部署再清理，否则启动同步会复活。

---

## 4. cost — 成本定价

### 功能与使用场景

按模型维护输入/输出单价，保存时同步进 new-api 定价系统（ModelRatio / CompletionRatio），用于计费展示与 cost 路由策略的成本比较。

### 工作原理

\`SyncCost\` 把 \`inputPer1kTokens\` 换算为 model ratio：内部基准是 1 ratio = $0.002/1K tokens；\`currency: CNY/RMB\` 时乘以 RMB 常量换算，避免直接除 0.002 把人民币价抬高约 7.3 倍。输出价换算为 completion ratio（output/input）。

### 字段速查

\`\`\`yaml
cost:
  currency: CNY          # CNY/RMB 走人民币换算，其余按 USD
  default:
    inputPer1kTokens: 0.01
    outputPer1kTokens: 0.02
  models:
    glm-5.3:
      inputPer1kTokens: 0.5
      outputPer1kTokens: 1.2
\`\`\`

**注意**：任务类接口（如 /v1/videos 按次计费）不走这里，读的是 options.ModelPrice；cost.models 只影响 token 单价报表。

---

## 5. alarm — 告警

### 功能与使用场景

token 用量与循环调用告警。整块可省略，省略的字段落内置默认。

### 字段速查

\`\`\`yaml
alarm:
  feishu-webhook: https://open.feishu.cn/...  # 留空则回落编译内置的 spk-os-alarm
  one-req-tokens: 200000        # 单请求 token 阈值（默认 20W）
  tokens-per-minute: 1200000    # 每分钟 token 阈值（默认 120W）
  interval: 600000              # 毫秒，同类告警去重窗口（默认 10 分钟）

  # 循环调用检测：同一 client+model 在 loop-window-ms 内达到 loop-min-hits 次
  # 且每次 tokens >= loop-min-tokens、响应 < loop-max-resp-ms、请求体大小
  # 互差 < loop-size-diff-pct% 即判异常；后续命中罚 loop-sleep-ms 延迟返回
  loop-min-tokens: 50000
  loop-size-diff-pct: 1.0
  loop-max-resp-ms: 5000
  loop-sleep-ms: 180000
  loop-window-ms: 60000
  loop-min-hits: 5
\`\`\`

### 工作原理

单请求/分钟 token 超阈值经 feishu webhook 推飞书，interval 毫秒内同类告警去重。循环检测四个条件**同时满足**才计数，防误报（历史上 int 字段吞掉 0.2% 小数、不校验响应时间造成过误报，现已全部修正）。

---

## 附：整链路一图

\`\`\`
请求 → model_name_mapping（改写模型名，不受开关控制）
     → GatewayStrategyMiddleware（选组→识别→亲和/候选链→锁定渠道→改写 model）
     → distributor（按锁定渠道 ID 直发）
     → 上游失败 → model 重试 → provider 熔断切换（300s 冷却）→ 链尾兜底
\`\`\`

保存链路：Save & Apply → ParseAndValidate（llm_gateway.default 与 providers 必填校验）→ DB option + 原子写文件 → 内存 swap → 正向同步渠道 + 同步成本定价。直接改 /data 文件会被 DB option 优先级压住，**必须走页面 Save & Apply**。
`
