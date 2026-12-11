<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Waiting 计算设计

Waiting 估算新请求进入目标引擎队列后多久能开始执行，以及已有任务多久清空。第一版采用先来先服务（FCFS）和固定 K 个并发槽。以下按一次调用的执行顺序说明；签名采用 **（具名出参）接口名（具名入参）**。三个外部提供方在创建 Waiting 组件时注入。

## 1. 接收请求并筛选活动任务

```text
(admissionWait time.Duration, backlogDrainTime time.Duration, err error)
    EstimateWaiting(ctx context.Context, hostUUID string, engine string, workloads []Workload)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
| --- | --- | --- | --- | --- |
| 入 | ctx | 调用上下文 | context.Context | 从调用者传递给所有依赖查询，支持取消与超时。 |
| 入 | hostUUID | 目标节点唯一标识 | string | 取目标节点的 HostUUID。 |
| 入 | engine | 推理引擎名称 | string | 指定该节点上的引擎队列。第一版假设这两个标识能唯一定位一个队列。 |
| 入 | workloads | 任务记录列表 | []Workload | 直接使用 [现有类型](ranking.go)。调用者传入快照中已有任务；Waiting 只读下表所列的任务字段，按目标节点和引擎过滤。待估的是新到达队尾的新请求。 |
| 出 | admissionWait | 新请求准入等待时长 | time.Duration | 等待首次准入的时长。 |
| 出 | backlogDrainTime | 已有任务全部完成所需时长 | time.Duration | 原有任务全部完成的时长。 |
| 出 | err | 调用错误 | error | nil 时两个时长有效。资料不足且没有可用回退时返回可识别的 ErrWaitingUnavailable；参数错误、依赖错误及取消分别报告。出错时不消费两个时长。 |

下表沿用 [Scheduler 源码](../nvpair-job-scheduler/state.go) 的 Go 字段名、JSON 名、类型和含义。

| 字段名 | 中文名称 | JSON 名 | 类型 | Waiting 的用法 |
| --- | --- | --- | --- | --- |
| `availableNode.HostUUID` | 目标节点唯一标识 | `hostUuid` | `string` | 确定本次估算的目标节点。 |
| `workload.ScheduledOn` | 任务分配到的节点 | `scheduledOn` | `string` | 与 HostUUID 匹配，只计入已分配给该节点的任务。 |
| `workload.State` | 任务状态 | `state` | `string` | 按原规则保留 queued、running 两类活动任务。 |
| `workload.Engine` | 推理引擎名称 | `engine` | `string` | 区分目标引擎，也是任务复合键的一部分。 |
| `workload.OriginatedFrom` | 请求来源节点 | `originatedFrom` | `string` | 任务来源节点，参与定位该任务的预测记录。 |
| `workload.RunID` | 进程运行批次标识 | `runId` | `string` | 区分进程运行批次，避免重启后任务 ID 冲突。 |
| `workload.ID` | 任务编号 | `id` | `string` | 批次内任务标识，与来源、引擎和运行批次共同定位任务。 |

对每个目标引擎，先按 ScheduledOn、Engine 和 State 筛出活动任务，筛选出哪些任务需要计算时间；
再用原有复合键 **(OriginatedFrom, Engine, RunID, ID)** 关联各任务的预测和执行进度，找到具体是哪一个任务，因为单独用ID可能会重复。

## 2. 读取队列与运行进度

```text
(k int, running []RunningTask, queued []TaskKey, err error)
    ReadQueue(ctx context.Context, hostUUID string, engine string)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
| --- | --- | --- | --- | --- |
| 入 | ctx、hostUUID、engine | 调用上下文、目标节点唯一标识、推理引擎名称 | 分别为 context.Context、string、string | 原样传递入口的上下文、节点和引擎标识。 |
| 出 | k | 并发槽位数 | int | 外部提供的有效并发上限，必须为正。 |
| 出 | running | 占用槽位的任务列表 | []RunningTask | 同一次队列观测中占槽的任务及其执行进度。 |
| 出 | queued | 按队序排列的任务键列表 | []TaskKey | 同一观测中尚未占槽的已有任务，顺序即 FCFS 准入顺序。 |
| 出 | err | 调用错误 | error | 缺少可靠的任务关联、阶段或队序时报告不可用；成功返回空列表表示已确认队列为空。 |

| 字段名 | 中文名称 | 类型 | 用法 |
| --- | --- | --- | --- |
| RunningTask.Key | 任务复合标识(OriginatedFrom, Engine, RunID, ID) | TaskKey | 关联 Workload 和第三、第四部分保存的预测。 |
| RunningTask.Phase | 当前执行阶段 | string | 第一版接受 prefill 或 decode，决定使用哪种剩余耗时公式。 |
| RunningTask.GeneratedTokens | 累计已生成的词元数 | *int | decode 阶段累计生成量，非负；nil 表示未知。prefill 阶段无需填写。 |

外部模块可以从引擎观测或接入侧的 FCFS 入队记录取得队序。
PAIR 在代理确认响应时将任务标为 running，单凭该状态无法识别正在 Prefill 的任务，因为在prefill的任务也是running，但是因为没有返回，pair会当作queued状态；这个设计目前对我们没有影响，因为正在prefill的任务，我们也是计算P+D的时间。
Waiting 用 TaskKey 核对运行集、等待队列与本轮活动 Workload；检查重复、遗漏和跨队列任务。两个观测若因状态变化无法对齐，本轮返回不可用，让调用者在下一快照重算。不要将未关联的负载计为零。

## 3. 按执行阶段查询预测并计算时长

```text
(prefill time.Duration, err error)
    LookupPrefill(ctx context.Context, key TaskKey, hostUUID string)

(fullDecode time.Duration, err error)
    LookupFullDecode(ctx context.Context, key TaskKey, hostUUID string)

(expectedTokens float64, tpot time.Duration, err error)
    LookupDecodeProgressEstimate(ctx context.Context, key TaskKey, hostUUID string)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
| --- | --- | --- | --- | --- |
| 入，共用 | ctx | 调用上下文 | context.Context | 传递调用上下文。 |
| 入，共用 | key | 任务复合标识(OriginatedFrom, Engine, RunID, ID) | TaskKey | 索引该任务已保存的预测，同时通过 key.Engine 标识引擎。 |
| 入，共用 | hostUUID | 目标节点唯一标识 | string | 指定采用哪个节点的 Prefill 预测或 Decode 速率。 |
| 出，第三部分 | prefill | 完整预填充耗时 | time.Duration | 第三部分已保存的该任务在目标实例上的完整 Prefill 耗时，非负。 |
| 出，第四部分 | fullDecode | 完整解码耗时 | time.Duration | 完整 Decode 耗时；第四部分用已保存的长度预测和节点速率换算，处理首 token 归属及固定开销。 |
| 出，第四部分 | expectedTokens | 预计总输出词元数 | float64 | 该任务已保存的预计总输出量，采用与 GeneratedTokens 相同的计数口径。 |
| 出，第四部分 | tpot | 每个输出词元的生成耗时 | time.Duration | 当前档位生成一个输出 token 的预计时间，必须大于零。 |
| 出，共用 | err | 调用错误 | error | 查不到预测或速率时返回可识别的不可用错误；有效的零时长与缺少记录分别表示。 |

| 任务阶段 | 调用哪些接口 | 计算结果与去向 |
|---|---|---|
| 排队中 | `LookupPrefill`、`LookupFullDecode` | `prefill + fullDecode`，按 FCFS 队序加入 `QueuedServiceTimes`。 |
| 正在 Prefill | 同上 | `prefill + fullDecode`，加入 `RunningRemaining`。完整 Prefill 包含已执行的部分，此处为粗估。 |
| 正在 Decode | `LookupDecodeProgressEstimate` | `(expectedTokens − GeneratedTokens) × tpot`，加入 `RunningRemaining`。若已生成量未知，或任务仍活跃但预计输出已耗尽，使用经校准的历史剩余时长；无法回退则返回 `ErrWaitingUnavailable`。 |

## 4. 模拟槽位释放并验收

```text
(AdmissionWait time.Duration, BacklogDrainTime time.Duration) SimulateWaiting(K int, RunningRemaining []time.Duration, QueuedServiceTimes []time.Duration)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
| --- | --- | --- | --- | --- |
| 入 | K | 并发槽位数 | `int` | 同一执行队列的并发槽数。 |
| 入 | RunningRemaining | 运行中任务的剩余时长列表 | `[]time.Duration` | 一项对应一个忙槽的剩余占用时长，项数至多为 K。 |
| 入 | QueuedServiceTimes | 排队任务的服务时长列表 | `[]time.Duration` | 已有排队任务各自的预计服务时长，按准入顺序排列。 |
| 出 | AdmissionWait | 新请求准入等待时长 | `time.Duration` | 新请求首次能占槽的等待时间，作为四阶段总时延的 Waiting 项。 |
| 出 | BacklogDrainTime | 已有任务全部完成所需时长 | `time.Duration` | 假设不再加入新请求，当前积压全部执行完毕所需时间。 |

忙槽的初始释放时间取 RunningRemaining，空槽取零。依次将每个排队任务放入最早释放的槽，把该任务的服务时间加到槽的释放时间上。安排完已有任务后，最小释放时间就是 AdmissionWait，最大释放时间就是 BacklogDrainTime。

此接口只接收完整、非负的时长。连续批处理引擎采用本公式时，结果属于固定槽位近似。

| 联调场景 | 输入 | 预期结果 |
|---|---|---|
| 两个忙槽，另有一个排队任务 | K=2；两条 Decode 任务的预计总输出均为 100，已生成量分别为 70、20，每词元 100 ms；队首任务 Prefill 1 秒、Decode 3 秒。 | 忙槽剩余 3 秒、8 秒。队首任务在第 3 秒进入第一个槽，第 7 秒释放，故准入等待 **7 秒**、积压清空 **8 秒**。 |
| 缺少运行进度 | 上例第一条 Decode 任务的已生成量为 nil，且无历史回退。 | 入口返回 `ErrWaitingUnavailable`。 |
| 已确认无积压 | K > 0，运行集、等待队列及目标活动任务集均为空。 | 两个时长均为 0，err 为 nil。 |
