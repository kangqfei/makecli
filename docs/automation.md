# 使用命令配置采购订单通知

例如，采购订单创建且金额超过 10 万时，以采购系统要求的格式发送订单号。先用应用的实际对象、字段和已授权的接收地址替换示例值。若接收方需要的是全部标准事件，而不是由 Make 判断条件并组装请求，应配置事件订阅。

~~~yaml
key: purchase_alert
name: 大额采购订单提醒
type: Make.Automation
meta: {version: "1.0.0"}
properties:
  trigger:
    type: Make.Trigger.RecordCreated
    meta: {version: "1.0.0"}
    properties:
      entityKey: purchase_order
      condition: amount > 100000
  steps:
    - key: notify_purchasing
      type: Make.Action.HTTP.Request
      meta: {version: "1.0.0"}
      properties:
        method: POST
        url: https://purchasing.example.com/order-alerts
        body:
          orderNumber: "{{_trigger.record.orderNo}}"
~~~

以下命令操作 Beta 环境，启用后也会发送真实请求。生产环境需显式指定 `--appRole prod`。如需认证，在 HTTP 动作的 `properties.headers` 中使用自动化密钥的完整引用，例如 `Authorization: "{{ _context.secrets.API_TOKEN }}"`。不要在引用前拼接 `Bearer`，也不要将明文写入文件或命令。

~~~sh
makecli automation validate -f purchase-alert.yaml --app purchasing
makecli automation create -f purchase-alert.yaml --app purchasing
makecli automation get purchase_alert --app purchasing > purchase-alert.json
~~~

新建规则默认停用。只改一个字段时，编辑上一步取回的完整定义，然后执行 `automation update purchase_alert -f purchase-alert.json`，使用相同的 App 参数。省略 `status` 可保留当前启停状态。已启用的规则变更会立即生效；检查变更路径后加 `--confirm`。创建超时先按原 key 查询，不要换 key 再创建。

创建或修改后，CLI 会读回并核对规则。如果提示“write accepted but definition changes not confirmed”，表示写请求已被受理，但尚未读到预期配置。先在同一应用环境用 `automation get` 核对，不要直接重试写入。

~~~sh
# 核对接收地址和发送内容后再启用
makecli automation enable purchase_alert --app purchasing --confirm
makecli automation run list --key purchase_alert --app purchasing

# 用列表里的实际 runId 替换 10001
makecli automation run get 10001 --app purchasing

# 需要停止后续触发时再执行
makecli automation disable purchase_alert --app purchasing
~~~

校验通过不代表已执行。运行详情的 `recordReady=false` 表示记录尚未就绪；就绪后查看 Run 状态及各动作结果。停用只停止后续触发，不清空运行记录。

## 恢复失败的执行

先用 `automation run get` 核对失败步骤、原目标和已成功的动作。确认需要恢复后只选一种方式。

- `run retry` 从失败步骤恢复，使用原输入、原目标和当前密钥。例如恢复上述采购提醒，确认原目标仍可信后执行 `makecli automation run retry 10001 --app purchasing --request-id retry-10001-01 --confirm`。
- `run replay` 仅用于失败的定时任务，按当前配置新建执行，已成功的动作也会重复。不能用它重新执行上述记录触发的采购提醒。

每次新的恢复操作使用新的 `--request-id`。超时或遇到 504 时，先查执行记录和接收方处理结果。如需重发同一次请求，复用原命令、参数和请求 ID。仅在接收方能安全处理重复请求时，才可确认结果未知的步骤并使用 `--confirm-uncertain-outcome`。
