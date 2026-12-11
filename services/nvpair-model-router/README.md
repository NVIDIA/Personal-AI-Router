<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Latency prediction

本模块定义节点级排名的一次计算周期。调用方注入南向数据源、排名算法和北向输出。当前交付为独立 Go 包。PAIR 的 Broker 和 Scheduler 仍走原有调度路径。`nvpair-proxy` 在设置环境变量 `NVPAIR_ESTIMATES_URL` 后，会按请求调用本模块对候选节点排序；未设置时同样走原有调度路径。

| 边界 | Go 接口 | 数据含义 |
|---|---|---|
| 南向 | `SnapshotSource.Snapshot` | 返回同一观测时刻的节点、GPU 样本和工作负载。节点键为 `hostUuid`，任务按 `scheduledOn` 关联节点。 |
| 算法 | `ScoreRanker.Rank` | 按 `score = Q − λ × C` 降序排列。Q 由调用方提供，C 是同一请求在该节点上的四阶段耗时之和，以秒参与评分。 |
| 北向 | `RankingSink.Publish` | 接收最优节点在前的完整排名。空节点集合对应空排名，可用于清除旧结果。 |

南向适配器可消费与现有 Scheduler 一致的四种 Broker 消息：

- `discovery:nodes-changed` 替换节点集合。
- `scheduler:telemetry` 提供最高 GPU 利用率、有效标志和采样年龄。适配器可用接收时间减去 `msSince` 得到采样时间。
- `workloads:upsert` 提供任务状态和毫秒时间戳。复合身份为来源节点、引擎、运行批次和请求 ID。`startedAt` 表示代理观测到后端开始产出响应内容。
- `workloads:remove` 按来源节点和请求 ID 移除匹配记录。

将 `ScoreRanker{Lambda: lambda, Quality: quality, Stages: stages}` 作为第三个参数传入 `RankOnce(ctx, source, ranker, sink)`。两项数据提供函数应绑定同一个请求或参考工作负载。`Stages` 提供准入等待、完整加载、预填充和完整解码时长。λ 的单位为质量分/秒，取零时仅按 Q 排序。同分按节点 ID 字典序排列；无法计算得分的节点保留在末尾。数据提供方可返回 nil 表示缺失，返回错误会中止本轮发布。生产数据提供方和 Broker 接线仍需由接入层提供。

`nvpair-proxy` 的接入方式（`services/nvpair-proxy/latency_route.go`）：设置 `NVPAIR_ESTIMATES_URL`（只接受本机回环 IP 的 HTTP 地址，超时 2 秒）后，每个推理请求都会向该地址 POST `{engine, model, path, request, hosts}`，其中 `request` 是推理请求体原文，`hosts` 是参与排序的候选节点。返回的 `{lambda, estimates}` 交给 `RankRequest(ctx, hosts, estimates, lambda)` 排序，排序后再把处于冷却期的节点放到末尾。参与排序的节点不足两个或用户手动固定了节点时不调用估算服务，候选顺序保持不变；估算请求失败或没有任何节点能算出得分时，回退到 `reserveCandidate` 的原有路径。占用记录与原有路径一致：排序并处理冷却期后排在第一的节点会被记一笔在途占用，请求结束时释放，因此走原有路径的请求会把它算作该节点的负载。只有一个候选节点时同样经 `reserveCandidate` 记录；手动固定节点时不记录。

候选节点必须支持客户端指定的模型。Proxy 只使用针对该模型的评分，并在重试时保留原始请求体。无法取得可用评分时，沿用已有的候选选点策略。

启用 Estimator 后，推理请求可省略 `model`。Proxy 从当前引擎可路由的节点中选择 Estimator 能评分且确实上报了目标模型的部署，并将选中的模型名写入后端请求。生效的手动节点选择限制候选范围。同一节点上报多个模型时，各模型分别估算 Q 和四阶段时延。每台节点保留 score 最高的模型，同分时按模型名字典序选择，再由 Proxy 比较各节点。请求一旦选定模型，重试也只使用该模型。没有可用评分时，自动选模返回 HTTP 503。

## 估算服务 `nvpair-estimator`

`estimator/` 是估算服务的实现，`cmd/nvpair-estimator/` 是它的可执行程序。Broker 在设置了 `NVPAIR_ESTIMATES_URL` 时启动它（可用 `--estimator-path` 指定路径），并把与调度器相同的四条消息转发给它：`discovery:nodes-changed`、`scheduler:telemetry`、`workloads:upsert`、`workloads:remove`。它从这些消息里得到每个节点部署和已加载的模型、GPU 利用率，以及各节点上排队和运行中的请求。

| 环境变量 | 取值 | 说明 |
|---|---|---|
| `NVPAIR_ESTIMATES_URL` | 如 `http://127.0.0.1:8261` | 估算服务的监听地址，必须是本机回环地址。代理用同一个变量作为发送地址，Broker 只在它有值时启动估算服务。 |
| `NVPAIR_ESTIMATOR_MF_ROUTER_URL` | 默认 `http://127.0.0.1:8200` | 质量预测服务（`mf_router serve`）的地址。 |
| `NVPAIR_ESTIMATOR_CONFIG` | JSON 文件路径 | 可选，字段见下表。 |

`NVPAIR_ESTIMATOR_CONFIG` 的字段：

| 字段 | 默认值 | 说明 |
|---|---|---|
| `lambda` | 0.1 | score = Q − λ × C 里的 λ，单位是质量分/秒。 |
| `decode_seconds` | 2 | 解码耗时，按固定值计算。 |
| `default_slots` | 1 | 队列观测省略 K 时采用的默认并发槽数。设置 hosts[节点].slots 可显式覆盖观测容量。 |
| `hosts` | 空 | 按节点覆盖设置，键是节点的 `hostUuid`：`model`（历史配置字段；自动选模使用上报的模型清单）、`slots`、`load_bytes_per_second`（加载模型时读取权重的速度）。 |
| `models` | 空 | 按模型设置，键是模型名：`weight_bytes`（权重大小）、`load_path`。 |

每个节点按以下方式估算：

- 质量 Q：取请求体里最后一条用户消息，调用质量预测服务的 `/v1/quality`。
- 预填充：Estimator 将原始请求交给本机 Python Prefill 服务，按实例的最终 token IDs、预计可复用前缀和负载档位计算，并保存结果供查询。
- 加载：权重大小除以读取速度。`models` 和 `hosts` 里没有配置这两项时，无法估算加载耗时的节点不返回结果。
- 准入等待：根据该节点上排队和运行中的请求，用 `latency-prediction/waiting` 计算。按已有任务的复合键查询各自的预测与进度。
- 解码：`decode_seconds`。

请求指定模型时，只给上报了该模型的节点评分。Ollama 允许省略默认的 `:latest`；其他规格标签参与匹配。

Waiting 观测适配器由环境变量 `NVPAIR_WAITING_URL` 指定。Estimator 按节点和引擎发起 `GET ?hostUUID=…&engine=…`。提供方需返回同一轮观测的 JSON，含 `HostUUID`、`Engine`、整数 `K`、`Running`、按 FCFS 排序的 `Queued` 和 `Predictions`。已确认空队列用两个空数组表示。缺少观测或任务对不上时跳过该节点。

`Running` 每项含 `Key`、`Phase`（prefill 或 decode）和可选的 `GeneratedTokens`。`Queued` 每项是任务键。任务键含 `OriginatedFrom`、`Engine`、`RunID`、`ID`。`Predictions` 按 `Key` 关联各任务已保存的 `Prefill`、`Decode`、`ExpectedTokens`、`TPOT`、`HistoricalRemaining`，只需提供相应阶段使用的字段。时长单位为纳秒。仓库内的 Estimator 消费该接口，部署时须对接能观测引擎队列并读取逐任务预测的数据源。

HTTP 接口：

- `POST <NVPAIR_ESTIMATES_URL>`：请求体 `{engine, model, path, request, hosts}`，返回 `{lambda, estimates}`。`estimates` 以节点为键，每个值是 `{quality, stages, model}`，`stages` 含 `AdmissionWait`、`Loading`、`Prefill`、`Decode` 四个纳秒数。请求体不是 chat 或 generate 请求时返回 400，质量预测服务没有应答时返回 503。
- `GET <NVPAIR_ESTIMATES_URL>/status`：返回质量预测服务是否就绪、λ、解码秒数，以及各节点部署和已加载的模型数、GPU 利用率、活动请求数。

在此目录执行 `go test ./...` 验证接口契约。

### 在线 Prefill

在 `latency-prediction/prefill` 运行 `python prefill_server.py --table samples.csv --adapter deployment_adapter`。Estimator 设置 `NVPAIR_PREFILL_URL=http://127.0.0.1:8262/estimate`。CSV 列为 `profile_id,gpu_percent,cpu_percent,bandwidth_gbps,prefill_tps`，允许附带 Decode TPS。相同 profile、GPU 和 CPU 档位的有效 Prefill TPS 取平均。

部署模块 `deployment_adapter.create_adapter()` 返回本机的适配器。其 `originated_from` 应与 Broker 填入 Workload 的来源一致，`prefixes` 提供已注册实例的 PrefixLookup，`disabled` 和 `unsupported` 分别列出明确禁用前缀缓存和不支持后缀估算的实例。`prepare(host,engine,model,request)` 返回 `instance_id,profile_id,token_ids,gpu_percent,cpu_percent` 组成的字典，负责实际推理模板、tokenizer、派发前负载和实例映射。服务自身不采集这些观测。未找到观测或测速档位的节点无法获得本轮评分。

每个代理实例将 RunID、ID 随请求传给 Estimator，首次路由与重试沿用相同键。向同一来源节点的 Prefill 服务 POST /lookup 或 /discard，请求字段为 Engine、HostUUID、RunID、ID，分别用于查询纳秒耗时和释放记录。部署适配器需在任务终止后协调清理。

联调时可在 Prefill 启动命令中添加 `--baseline-fallback`。优先使用同一 profile 的 GPU/CPU 联合档；无可用档位时，使用该 profile 的 `baseline_0` 请求平均 Prefill TPS，并在日志中标记 temporary baseline_0。默认不开启。带宽列允许留空。单资源档位的统计表用于分析；启动时 `--table` 指向逐请求 CSV。
