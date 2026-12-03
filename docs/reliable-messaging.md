# 可靠消息消费与支付状态收敛

本说明描述两条链路的可靠性改造：

1. 支付服务消费 `product_events`，把商品同步到支付渠道；
2. 支付结果通过订单服务的 `UpdateOrderStatus` 改写订单 `payment_status`。

改造前的问题：重复投递导致支付渠道重复建档；回调乱序/重放覆盖订单终态；
低级消费者从 `OffsetNewest` 启动且不提交 offset，重启会丢消息；处理失败被
`log` 后静默跳过；停机时在途消息没有收敛手段。

## 1. 商品事件消费：幂等 + 可恢复

### 1.1 组件划分

| 组件 | 位置 | 依赖 |
| --- | --- | --- |
| 通用分区消费循环（重试、offset、停机） | `pkg/kafka/stream` | 仅标准库 |
| 内存消息源（本地验收） | `pkg/kafka/stream.MemoryMessageSource` | 仅标准库 |
| sarama 生产接线（手动 offset 提交） | `pkg/kafka.NewSaramaMessageSource` | sarama |
| 幂等处理器（台账 + 死信判定） | `payment/sync` | 仅标准库 |
| gorm 事件台账 | `payment/internal.EventLedger` | gorm |
| 重试安全的商品同步适配器 | `payment/internal.ProductSyncAdapter` | gorm |

把核心逻辑放在只依赖标准库的包里，是为了让验收测试在没有 broker、没有真实
支付渠道、也没有第三方模块的环境里用内存假件直接跑通。

### 1.2 幂等：同一事件只产生一次有效结果

- 事件键 `EventKey = sha256(原始消息 payload)`。同一条消息被重复投递时，
  payload 完全一致，键也一致。
- `processed_product_events` 表对 `event_key` 建唯一索引。处理器先
  `CreateIfAbsent`（`ON CONFLICT DO NOTHING`）抢占一行：
  - 已存在且 `succeeded`：直接确认成功，**不再调用支付渠道、不写本地商品表**；
  - 已存在且 `dead_lettered`：跳过，不会被意外复活；
  - 已存在且 `processing`：说明上次进程在处理中途崩溃，本次安全重放。
- 支付渠道侧兜底：`ProductSyncAdapter.RegisterProduct` 先查本地商品是否已
  存在，存在则跳过渠道建档；本地 `products.product_id` 也加了唯一索引，
  `SaveProduct` 改为 upsert，即使渠道调用成功而台账落库失败后重放，也不会
  产生第二条本地记录或重复建档。
- 对同一商品的**不同**事件（例如两次不同的更新），payload 不同、键不同，
  因此都会被正常应用；只有真正重复的同一条消息才被去重。

### 1.3 可恢复：失败不丢，重启继续，直到成功或明确放弃

- offset 只在处理器**持久化成功之后**才通过 `MarkProcessed` 推进
  （提交 `offset+1`）。处理返回 error 时不推进，broker 会重投同一条消息。
- 消费组 `payment-product-events` 的已提交 offset 由 sarama
  `OffsetManager` 管理；启动时从已提交 offset 恢复，没有已提交 offset 时从
  最旧位置开始，而不是 `OffsetNewest`。
- 瞬时失败按指数退避（0.2s 起，上限 30s）在**同一条消息**上重试，分区内
  严格串行，不会越过失败消息去消费后面的消息。
- **明确的放弃条件**：同一条消息累计失败达到 `DefaultMaxAttempts`（5 次，
  可通过 `WithMaxAttempts` 覆盖）后，台账行被置为 `dead_lettered` 并保留
  失败原因，此时才确认消息（推进 offset），避免毒消息无限阻塞分区。
  无法解析、字段缺失、未知事件类型等不可恢复消息会立即进入死信，同样不会
  被静默丢弃。

### 1.4 优雅停机：不拉新、在途收敛、无半处理

`main.go` 用 `signal.NotifyContext(SIGINT, SIGTERM)` 驱动：

1. context 取消后，消费循环的 `select` 立即停止从分区拉取新消息；
2. 正在处理的消息：
   - 能在取消前处理完 → 正常 `MarkProcessed`，offset 提交；
   - 处理中收到取消 → 处理器返回 context 错误，**不 mark**，offset 停在原
     位，重启后该消息被原样重投（由幂等台账保证重放安全）；
3. 每个分区流 `AsyncClose` 后 `Close`，同步 flush 已标记的 offset；
4. gRPC `GracefulStop`、HTTP server `Shutdown`，等待全部 goroutine 退出。

因此不存在“offset 已提交但业务没做完”或“业务做了一半进程退出”的半处理状态。

## 2. 订单支付状态：状态流转约束

状态机规则集中在 `order/models/payment_status.go`：

- 终态：`paid`、`Success`、`failed`、`Failed`、`refunded`。
- `EvaluatePaymentStatusTransition(current, incoming)`：
  - 入参与当前状态相同 → `TransitionNoop`（幂等成功，无副作用）；
  - 当前已终态且入参不同 → `TransitionRejected`（拒绝改写）；
  - 其余 → `TransitionAllowed`。

仓储层 `UpdateOrderPaymentStatus` 用**单条条件 UPDATE** 原子实现，避免
读-改-写竞态：

```sql
UPDATE orders SET payment_status = ?
WHERE id = ?
  AND payment_status <> ?
  AND COALESCE(payment_status, '') NOT IN (<终态集合>);
```

- `RowsAffected > 0` → 实际更新（`PaymentStatusUpdated`）；
- 未更新且当前值等于入参 → 重复回传，`PaymentStatusNoop`，不产生写；
- 未更新且当前是终态 → 迟到/乱序旧状态，`PaymentStatusRejected`，库存状态
  保持不变；
- 订单不存在 → `ErrOrderNotFound`。

gRPC `UpdateOrderStatus` 对 noop 与 rejected 都返回成功：从调用方视角订单已
处于正确状态，重试回调不会改变任何东西，也不会触发额外副作用。

支付服务 webhook 侧同时做了交易幂等：`transactions.payment_id` 加唯一索引，
重放的 webhook 命中同状态交易时直接返回，不再写库或再次回调订单服务。

## 3. 本地验收（不依赖真实支付渠道 / broker）

所有验收都用内存假件，可直接运行：

```bash
go test -race -count=1 ./pkg/kafka/stream/   # 重试、offset、重启恢复、停机交回
go test -race -count=1 ./payment/sync/       # 幂等建档、死信、崩溃重放、重复/乱序
go test -race -count=1 ./order/models/       # 支付状态机判定
```

关键用例：

- `stream/runner_test.go`
  - `TestRun_FailingMessageIsRetriedAndOffsetNotAdvanced`：失败期间 offset 不推进；
  - `TestRun_ResumesFromCommittedOffsetAfterRestart`：重启从未提交位置续消费；
  - `TestRun_ShutdownHandsBackInFlightMessageWithoutMarking`：停机时在途消息
    不 mark，重启后被重投；
  - `TestRun_DeadLetterDecisionAcksPoisonMessage`：显式放弃后才推进。
- `payment/sync`
  - `TestProcessor_DuplicateCreatedEventRegistersProviderOnce`：重复建档事件
    只产生一次渠道建档和一次本地写；
  - `TestProcessor_PermanentFailureReachesExplicitGiveUpCondition`：达到最大
    尝试次数进入死信，死信重投不再调用渠道；
  - `TestProcessor_CrashMidProcessingIsReplayedIdempotently`：processing 残留
    行在重启后安全收敛为一次结果；
  - `TestProcessor_EndToEndWithStreamRestartAndRedelivery`：渠道宕机跨越重启，
    恢复后同一事件恰好成功一次；
  - `TestAcceptance_DuplicateAndOutOfOrderDelivery`：自造的重复 + 乱序事件
    序列，断言每个事件只有一次有效结果。
- `order/tests/acceptance_test.go`（需要 gorm/sqlite 模块，CI 环境运行）：
  乱序与重放回传下终态不被覆盖、重复状态为 noop。

## 4. 部署注意

- 新增/变更的表与唯一索引由 GORM `AutoMigrate` 自动建立：
  `processed_product_events`、`products.product_id` 唯一索引、
  `transactions.payment_id` 唯一索引。
- 消费组名固定为 `payment-product-events`；首次上线从最旧 offset 消费，
  之后按提交 offset 续跑。
- 死信记录保留在 `processed_product_events`（`status=dead_lettered`，含
  `last_error`、`attempts`、原始 `payload`），运维可据此人工修复后重置该行
  状态重新投递。
