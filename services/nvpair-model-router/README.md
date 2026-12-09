# Latency prediction

本模块定义节点级排名的一次计算周期。调用方注入南向数据源、排名算法和北向输出。当前交付为独立 Go 包，PAIR 的 Broker 和 Proxy 仍走原有调度路径。

| 边界 | Go 接口 | 数据含义 |
|---|---|---|
| 南向 | `SnapshotSource.Snapshot` | 返回同一观测时刻的节点、GPU 样本和工作负载。节点键为 `hostUuid`，任务按 `scheduledOn` 关联节点。 |
| 算法 | `Ranker.Rank` | 根据快照返回所有候选节点的有序列表。预测目标为当前快照下的节点级请求完成耗时；估计采用 `time.Duration`，数据不足可返回 nil。后续算法需明确采用的参考工作负载。 |
| 北向 | `RankingSink.Publish` | 接收最优节点在前的完整排名。空节点集合对应空排名，可用于清除旧结果。 |

南向适配器可消费与现有 Scheduler 一致的四种 Broker 消息：

- `discovery:nodes-changed` 替换节点集合。
- `scheduler:telemetry` 提供最高 GPU 利用率、有效标志和采样年龄。适配器可用接收时间减去 `msSince` 得到采样时间。
- `workloads:upsert` 提供任务状态和毫秒时间戳。复合身份为来源节点、引擎、运行批次和请求 ID。`startedAt` 表示代理观测到后端开始产出响应内容。
- `workloads:remove` 按来源节点和请求 ID 移除匹配记录。

`RankOnce` 只执行一次读取、排名和发布；不完整、重复、未知节点或负时延会阻止发布。此阶段没有预测公式、消息订阅器或生产发布器。后续对接 Proxy 时应明确如何消费时延排名，因为现有 Proxy 会使用 pending、GPU 压力和本地预留重新选点。

在此目录执行 `go test ./...` 验证接口契约。
