<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Prefill 时延估算设计

Prefill 回答一个问题：给定任务的最终输入，在指定推理实例上，从开始处理输入到完成预填充，预计需要多久？本模块按实例读取可复用的 KV 前缀，按设备负载查询实测速度，算出**完整 Prefill 耗时**并保存。Waiting 随后按任务和节点读取这个值。第一版使用已有离线压测表的 Prefill 速度列。

## 1. 计算：先求工作量，再换算时间

| 步骤 | 计算 | 口径 |
|---|---|---|
| 取得输入长度 | `InputTokens = len(tokenIDs)` | 使用目标模型、对应 tokenizer 和实际推理使用的最终 chat template；包含模板和特殊词元。 |
| 估算本次新计算量 | `ComputeTokens = InputTokens − EstimatedTokens` | 对仅需重算未命中后缀的引擎适用。每个实例单独查命中，已确认的前缀是预计命中的一部分。 |
| 估算耗时 | `PrefillSeconds = ComputeTokens / EffectiveTPS` | 直接采用表中单请求每秒新计算的输入词元数。此公式按完整 Prefill 阶段的有效速率换算。最后将秒转换为 time.Duration。 |

例如，输入为 **205 个词元**，普通全注意力模型块长为 64。A 命中 3 块，需计算 13 个词元；B 命中 1 块，需计算 141 个词元。假设对应档位的单请求实测速率分别为 100、300 词元/秒，结果是 **A 130 ms，B 470 ms**。这些数值用于验算。[参考方案第 3.1 节](../../../../docs/端侧协同LLM_Query路由_完整方案_V1.3.4.md)

## 2. 对上接口：计算一次，随后按键查询

以下采用 **（具名出参）接口名（具名入参）**。计算入口针对一个任务在一个候选实例上的预测；查询入口沿用 [Waiting 已定稿的签名](../waiting/waiting-design.md)。

```text
(prefill time.Duration, err error)
    EstimateAndStorePrefill(ctx context.Context, key TaskKey, hostUUID string,
                            instanceID string, profileID string, tokenIDs []int,
                            gpuPercent *uint32, cpuPercent *uint32)

(prefill time.Duration, err error)
    LookupPrefill(ctx context.Context, key TaskKey, hostUUID string)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法与来源 |
|---|---|---|---|---|
| 共用入参 | ctx | 调用上下文 | context.Context | 调用方传入，供依赖查询取消或超时。 |
| 共用入参 | key | 任务复合标识 | TaskKey | 复用 Waiting 的 OriginatedFrom、Engine、RunID、ID。 |
| 共用入参 | hostUUID | 目标节点标识 | string | 与任务键组成预测记录的查询键；不同节点的预测分别保存。 |
| 计算入参 | instanceID（mac-a-qwen，表示mac-a上面的qwen模型） | 模型实例标识 | string | 来自实例注册映射，定位本次请求实际使用的 KV 缓存。 |
| 计算入参 | profileID（例如RTX4090-Qwen3-8B-Q4-vLLM 可以指向一组特定硬件、模型、量化方式和引擎配置的压测记录） | 实测配置标识 | string | 部署侧将设备、模型版本及量化、引擎配置映射到压测表的配置。 |
| 计算入参 | tokenIDs | 最终输入词元序列 | []int | 接入侧将 prompt 按目标实例的模板和 tokenizer 编码。同一兼容配置可复用编码结果。 |
|  |
| 计算入参 | gpuPercent | 目标 GPU 使用率 | *uint32 | 取请求派发前目标 GPU 的使用率，范围 0～100，nil 表示未知。 |
| 计算入参 | cpuPercent | 整机 CPU 使用率 | *uint32 | 取同一时段目标节点的整机 CPU 使用率，范围 0～100，nil 表示未知。 |
| 共用出参 | prefill | 预计完整预填充耗时 | time.Duration | 成功时有效；Waiting 对排队中和正在 Prefill 的任务读取该值。 |
| 共用出参 | err | 调用错误 | error | 查询未命中、无可用表项、输入无效或依赖失败均可区分；出错时忽略耗时。 |

沿用 Waiting 第一版的队列假设：给定任务、节点和引擎能确定一个目标实例，即key。一次计算成功后按 `(key, hostUUID)` 保存结果给waiting使用，再返回成功。查询只读取已保存结果。预测记录保留至调用方不再需要该任务；任务终止、实例重启或部署切换时应避免新任务误读旧预测。

## 3. KV 命中：独立只读接口

```text
(estimatedTokens int, confirmedTokens int, err error)
    LookupPrefix(ctx context.Context, instanceID string, tokenIDs []int)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
|---|---|---|---|---|
| 入 | ctx | 调用上下文 | context.Context | 传递取消和截止时间。 |
| 入 | instanceID（mac-a-qwen，表示mac-a上面的qwen模型） | 模型实例标识 | string | 选择模型、tokenizer、块格式兼容的 reader 并定位实例。 |
| 入 | tokenIDs | 最终输入词元序列 | []int | 传入完整序列，reader 内部处理块边界及末词元。 |
|  |
| 出 | estimatedTokens | 预计可复用词元数 | int | 用于计算 ComputeTokens。 |
| 出 | confirmedTokens | 快照确认的连续前缀词元数 | int | 用于校验、解释命中估计，满足 0 ≤ confirmedTokens ≤ estimatedTokens ≤ InputTokens。 |
| 出 | err | 查询错误 | error | 表示调用失败，与成功返回零命中分开。 |

Prefill 的 Python 实现通过 `PrefixLookup.lookup_prefix(instance_id, token_ids)` 按实例读取前缀目录。[查询入口](vllm_apc/prefix_lookup.py) 同一模型实例上的请求可以复用相同前缀的缓存。当前 Go 模块尚未接入 Python 对象。[PrefixReader](vllm_apc/prefix_reader.py)

- **普通全注意力模型。** 目录从开头逐块匹配，遇到第一处缺失就停止；留最后一个词元用于计算 logits。N 个输入词元最多复用 `floor(max(N−1,0)/blockSize) × blockSize` 个词元。完成历史可支持估计，快照可支持确认。调用方无需再扣一次末词元。[CacheDirectory](vllm_apc/cache_directory.py)
- **混合或递归模型。** 由状态目录确定可恢复边界，再按对应引擎的恢复语义计算工作量；若工作量无法按未命中后缀换算，应返回不支持。完整输入曾经重复过，本身不能证明中间状态仍可恢复。[StateCacheDirectory](vllm_apc/state_directory.py)
- **数据维护。** 目录拥有方按观测顺序更新快照、处理重启和淘汰。对于明确关闭前缀缓存的实例，直接按全量输入计算；已启用却无法读取目录时，可以显式采用零复用的保守估计，并在诊断中注明原因。快照确认只代表观测时刻，校准时以引擎实际复用量为准。[目录更新与历史语义](vllm_apc/README.md)

## 4. 离线表与在线查表

每条原始样本记录**请求开始前**的目标 GPU 使用率（%）、整机 CPU 使用率（%）和实际显存读写带宽（GB/s），以及**随后执行该请求**测得的 Prefill 速度和 Decode 速度。这里取 Prefill 速度，单位为单请求每秒新计算的输入词元数。

**建表。** 对同一实测配置，按 GPU、CPU 使用率分档。同一二维档位内，保留原始带宽列，将各有效样本的 Prefill TPS 取算术平均，作为该档位的近似速度。例如同档位两条记录的带宽分别是 180、240 GB/s，Prefill 速度分别是 1,800、2,200 词元/秒，线上该档返回 2,000 词元/秒。GB/s 表示单位时间内实际读写的数据量；保留这列便于以后检验带宽差异造成的误差。

**在线查询。** `profileID` 选定适用的表，表内只按派发前的 GPU、CPU 使用率选档。两项可从 PAIR 的 Node Info 取得；多卡时取运行该模型的那张卡。在线和离线沿用相同的采样窗口与分档边界。[Node Info 采集与返回字段](../../nvpair-node-info/main.go)

```text
(effectiveTPS float64, err error)
    LookupPrefillRate(ctx context.Context, profileID string,
                      gpuPercent *uint32, cpuPercent *uint32)
```

| 方向 | 字段名 | 中文名称 | 类型 | 用法 |
|---|---|---|---|---|
| 入 | ctx | 调用上下文 | context.Context | 传递至性能表查询。 |
| 入 | profileID（例如RTX4090-Qwen3-8B-Q4-vLLM 可以指向一组特定硬件、模型、量化方式和引擎配置的压测记录） | 实测配置标识 | string | 选定设备、模型与引擎配置对应的压测表。固定配置下可以使用单一表标识。 |
| 入 | gpuPercent | 目标 GPU 使用率 | *uint32 | 按请求开始前的采样值选择 GPU 档。 |
| 入 | cpuPercent | 整机 CPU 使用率 | *uint32 | 按同一时段的采样值选择 CPU 档。 |
| 出 | effectiveTPS | 单请求有效预填充速率 | float64 | 返回对应档位的 Prefill TPS，须为有限正值。 |
| 出 | err | 查表错误 | error | 负载样本缺失、失效、超过百分比范围，或档位无有效速度时返回错误。 |

## 5. 联调验收

| 场景 | 预期 |
|---|---|
| 输入 205 词元、64 词元一块、三个完整块可复用 | ComputeTokens=13；档位的 TPS=100 时，查询已保存结果得到 130 ms。 |
| 预计命中 128，快照确认 64，输入 205 | ComputeTokens=77；确认部分已包含在预计命中中。 |
| 输入 64 词元，普通目录块长 64 | 因末词元预留，可复用完整块数为零。 |
| 同一任务分别在节点 A 和 B 计算 | 按各自实例查命中、按各自性能表算耗时，LookupPrefill 按 hostUUID 返回相应记录。 |
| 无可用速率或尚无预测记录 | 返回错误，调用方不会把零值当作瞬时完成。 |
