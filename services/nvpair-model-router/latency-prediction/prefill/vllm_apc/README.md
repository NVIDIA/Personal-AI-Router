<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# 缓存感知的设备与模型选择

假设你有两台 Mac，都能运行 Qwen。用户先发来一份长文，让第一台 Mac 做摘要；
接着又发来同一份长文，让模型列出三个要点。第一台 Mac 可能还保存着处理长文时算出的中间结果
（KV 缓存）。把第二个问题也交给它，就有机会跳过已经做过的计算。这个模块负责回答
**“这条请求交给哪台设备上的哪个模型？”** 业务程序拿到选择结果后，向对应的推理服务发送请求。

## Prefill 查询入口

从 `prefill/` 运行以下代码。用同一个目录对象接收缓存快照或完成事件，再按实例读取预计命中和确认命中：

```python
from vllm_apc import CacheDirectory, PrefixLookup

directory = CacheDirectory("qwen", block_size=64)
lookup = PrefixLookup({"mac-a-qwen": directory})
tokens = list(range(205))
directory.record_completed("mac-a-qwen", tokens)
hit = lookup.lookup_prefix("mac-a-qwen", tokens)
assert (hit.estimated_tokens, hit.confirmed_tokens) == (192, 0)
```

## “实例”指什么？

**一个模型实例，就是某个模型在某台设备上运行的一份。** 假设接入时登记了下面三份部署，
表中的 ID 都是接入方取的名字：

| 设备 ID（哪台机器） | 模型 ID（用哪个模型） | 实例 ID（具体运行的哪一份） |
|---|---|---|
| `mac-a` | `qwen` | `mac-a-qwen` |
| `mac-b` | `qwen` | `mac-b-qwen` |
| `mac-b` | `gemma` | `mac-b-gemma` |

两台 Mac 上的 Qwen 各有自己的缓存。只记“Qwen 处理过这份长文”，无法知道下一次该找哪台机器；
只记“mac-b 处理过”，也无法区分它运行的 Qwen 和 Gemma。因此缓存记录归到具体的实例 ID。
如果决策节点本身也运行模型，按同样方式把它登记为一行即可。

## 一条请求如何选到设备？

业务程序只传入用户的文本：`selected = router.route(query)`。此时目标模型尚未确定。
路由从注册表取得候选设备和模型，上表的两个 Qwen 和一个 Gemma 都参与比较。
选定后，业务程序用 `selected.instance_id` 查到具体服务地址，用 `selected.model_id` 调用模型。
`selected.device_id` 标明服务所在的机器。

1. **把文本转成编号。** 每个候选使用与其引擎一致的分词器，将文本拆成小片段（token）。
   每个片段在词表里有一个整数编号，这串编号就是 `token_ids`。调用方无需手工计算。
2. **查缓存目录。** 先以普通全注意力的整块查询为例，假设得到 `[11, 22, 33, 44, 55]`，每块有两个编号。
   路由先查“以 `[11, 22]` 开头”的记录，再查“以 `[11, 22, 33, 44]` 开头”的记录。
   目录用哈希（一段内容的固定长度标识）表示这些前缀，按实例分别查找。某一步查不到就停止。
3. **比较剩余工作量。** 如果 `mac-a-qwen` 两块都命中，预计还需算 1 个 token；
   如果 `mac-b-qwen` 只命中第一块，就还需算 3 个。假设同一段文本经 Gemma 自己的分词器
   得到 6 个 token，且 `mac-b-gemma` 没有命中，就还需算 6 个。三者中 1 最小，路由返回
   `Deployment(device_id="mac-a", model_id="qwen", instance_id="mac-a-qwen")`。
4. **执行并更新记录。** 业务程序把请求发给 mac-a 上的 Qwen。推理成功后，它可以告诉目录
   “这一份 Qwen 处理过这些 token”。这是一条历史线索，引擎之后可能为腾出空间而清掉实际缓存。

还有一个可选参数 `salt`，默认省略即可。它是调用方提供的缓存隔离标记。例如租户 A、B
使用不同标记时，即使输入完全相同，目录也会分别记账。查询和登记同一请求时须使用相同标记；
引擎侧的隔离由调用方和引擎另行约定。

## 快速开始：只用 Python 选择设备

将整个 `vllm_apc/` 目录复制到宿主项目的 Python 导入路径即可使用。
核心接口使用 Python 3.10+ 标准库。从包含该包的父目录运行下面的 Python 示例即可观察两次选路。
示例在内存中模拟一次成功回执，无需启动模型服务。

```python
from vllm_apc import CacheDirectory, Deployment, QueryRouter, TokenizerAdapter

def build_router(encode):
    # encode 由宿主提供，应使用目标服务相同的模板和分词器。
    directory = CacheDirectory("model-a-v1", block_size=64)
    replicas = [
        Deployment("local", "model-a-v1", "local-a"),
        Deployment("edge", "model-a-v1", "edge-a"),
    ]
    router = QueryRouter(
        (TokenizerAdapter(replica, encode), directory) for replica in replicas
    )
    return router, directory

# 离线演示用 UTF-8 字节作 token 编号；接入时换成目标部署的真实分词器。
encode = lambda text: list(text.encode("utf-8"))
router, directory = build_router(encode)
query = "缓存路由示例" * 10
assert router.route(query).device_id == "local"  # 冷启动按注册顺序

# 模拟宿主收到 edge-a 的成功推理回执，再发送相同输入。
directory.record_completed("edge-a", encode(query))
selected = router.route(query)
assert (selected.device_id, selected.model_id) == ("edge", "model-a-v1")
print(selected)  # Deployment(device_id='edge', model_id='model-a-v1', instance_id='edge-a')
```

注册时为每个部署分配唯一的 `instance_id`。模型版本、分词和块配置兼容的副本可以共享一个目录，
目录内的记录仍按实例隔离；配置不兼容的部署应使用各自的目录。
如果路由时传入 `salt`，记录历史时也应传入相同值。设备 ID 和实例 ID 到服务地址的映射由宿主维护。
目录只在进程内有效，重启后可重新接收设备快照，或从后续成功请求积累历史。

## 调用方、路由和引擎如何配合

```mermaid
sequenceDiagram
    participant C as 调用方
    participant R as QueryRouter
    participant A as 实例适配器
    participant D as 缓存目录
    participant E as 选中的推理引擎
    C->>R: 用户文本 query
    loop 每个已注册的候选模型实例
        R->>A: prompt_tokens(query)
        A-->>R: 与该实例输入一致的 token IDs
        R->>D: lookup(实例、tokens、salt)
        D-->>R: 预计命中长度、确认长度、最近完整重复时间（如有）
    end
    R-->>C: 设备、模型、实例 ID
    C->>E: 发送推理请求
    E-->>C: 生成结果及引擎提供的统计
    C->>D: 成功后记录该实例处理过的输入
```

| 源文件 | 职责 |
|---|---|
| [directory_router.py](directory_router.py) | 北向入口，过滤候选、读取命中估计、选择部署。 |
| [engine_adapter.py](engine_adapter.py) | 南向协议，描述部署信息以及如何取得目标实例的输入 token。宿主可注入本地分词函数或远程调用。 |
| [prefix_reader.py](prefix_reader.py) | 定义路由所需的只读接口 `PrefixReader` 和结果 `PrefixHit`。 |
| [cache_directory.py](cache_directory.py) | 管理各实例的历史观测与缓存快照，计算可复用的连续前缀。目录数据保存在进程内存中。 |
| [state_directory.py](state_directory.py) | 根据设备报告的状态检查点和 K/V 块，为递归式线性注意力与混合模型查找可恢复的位置。 |
| [hashing.py](hashing.py) | 将完整 token 块编码为带模型标识的前缀哈希链。 |
| [run_smoke.py](run_smoke.py)、[hybrid_smoke.py](hybrid_smoke.py)、[dual_smoke.py](dual_smoke.py) | 实验调用方，分别用于单机重复、单机分叉和双机选路对照。 |

实际 KV 张量的存储、分配和释放归推理引擎。路由只读取目录，因此单独调用 `route()`
不会产生新的缓存记录。宿主需在推理完成后登记历史，或在取得引擎快照后更新目录。

## 北向与南向接口怎么调用

“北向”指业务程序向路由询问该把请求发到哪里；“南向”指路由通过适配器取得候选引擎所用的输入编号。
当前北向入口是 Python 方法。下面按一次请求的执行顺序列出调用关系。

| 谁调用谁 | 调用 | 输入与返回 |
|---|---|---|
| 业务程序 → 路由（北向） | `selected = router.route(query)` | 传入请求文本，返回 `Deployment`。业务程序用 `selected.instance_id` 查已登记的服务地址，用 `selected.model_id` 指定生成模型。 |
| 路由 → 各候选适配器（南向） | `adapter.prompt_tokens(query)` | 传入同一文本，由各适配器按对应部署的模板和分词器返回整数序列。适配器通过 `adapter.deployment` 声明自己代表哪个实例。 |
| 路由 → 缓存目录 | `reader.lookup([instance_id], tokens, salt)` | 返回按实例 ID 索引的 `PrefixHit`，供路由比较。宿主在初始化时把适配器和目录成对注册。 |
| 业务程序 → 选中的引擎 | 例如 Splash 的 `POST /v1/completions` | 发送原始请求和选中的模型 ID，接收生成结果。此调用发生在 `route()` 返回之后。 |
| 业务程序 → 缓存目录 | `directory.record_completed(instance_id, tokens, salt)` | 推理成功后登记**选中实例**实际使用的输入编号。设备提供完整缓存快照时，接入方另行调用 `replace_snapshot()`。 |

**南向接入示例。** 假设宿主已有 `post(path, body)` 函数，负责向某一台 Splash 服务发送 HTTP POST，
检查响应成功后返回解析好的 JSON。下面的函数把这个客户端接成一个可注册的适配器：

```python
from vllm_apc import TokenizerAdapter

def splash_adapter(deployment, post):
    def encode(query):
        body = {"model": deployment.model_id, "prompt": query, "content": query}
        reply = post("/tokenize", body)
        return reply["tokens"] if "tokens" in reply else reply["token_ids"]

    return TokenizerAdapter(deployment, encode)
```

每个部署绑定自己的客户端和模型 ID。上述路径适用于已实测的 Splash 服务；
其他引擎可注入自己的分词方法。完整的 HTTP 调用、返回值校验及成功后登记见 [run_smoke.py](run_smoke.py)。

## 核心算法

### 1. 为完整前缀建立标识

适配器先按目标实例的模板和分词器取得 token IDs。普通目录每 `block_size` 个 token 计算一个哈希；
状态目录每 `match_unit` 个 token 计算一个哈希，分别为 K/V 和递归状态建立哈希链。
每一步都将“父哈希、本单元 token IDs、附加键”序列化后计算 SHA-256。
首块使用固定父哈希，每块的附加键包含模型标识。可选的 `salt` 加入首块，并经由父哈希影响后续整条链。
因此，两个请求即使中间某一块的 token 相同，只要此前的上下文不同，就会得到不同的块标识。

### 2. 按注意力类型查找可恢复的位置

注册每个部署时选择读取策略。普通全注意力模型可用 `CacheDirectory`；
递归式线性注意力和混合模型可用 `StateCacheDirectory`。两者都能直接作为
`QueryRouter` 的只读查询接口，业务程序继续调用 `route(query)`。

例如，两次输入共享前 192 个 token。递归层要从位置 128 续算，需要设备保留
“刚处理完前 128 个 token 时”的内部状态，称为状态检查点。

| 策略 | 如何处理这次输入 |
|---|---|
| 全注意力 | 从开头检查连续的 K/V 块，见下文。 |
| 递归式线性注意力 | 从后向前查找该前缀上已保存的状态。若仅保存了位置 128 的状态，就可以命中 128，即使更早的状态已经释放。 |
| 混合注意力 | 先确定连续 K/V 覆盖范围，再在范围内找最靠后的已保存状态。若 K/V 到 192、状态到 128，命中 128；只有位置 192 的状态而 K/V 仅到 128 时，命中 0。 |

下面的 `stored_hashes` 是一份完整快照，包含**此实例确实保留**的 K/V 和状态哈希，编码须与目录一致。
只有引擎返回的命中 token 总数时，无法据此构造快照。`block_size` 是 K/V 块长度，
`state_block_size` 是状态块长度（默认等于前者），`match_unit` 是哈希间隔（默认取两者的最大公约数）。
三个参数都以 token 为单位，哈希间隔须整除两种块长度。兼容副本可以共享目录并按实例分别上报。

```python
from vllm_apc import QueryRouter, StateCacheDirectory

def register_hybrid(adapter, stored_hashes):
    directory = StateCacheDirectory(
        adapter.deployment.model_id, block_size=64, state_block_size=64,
        match_unit=64, kind="hybrid",
    )
    directory.replace_snapshot(adapter.deployment.instance_id, stored_hashes)
    return QueryRouter([(adapter, directory)]), directory
```

纯递归模型使用 `kind="recurrent"`。如果引擎报告的是实际驻留的边界和相应前缀，
可用 `kv_hashes(tokens, salt)` 和 `state_hashes(tokens, salt)` 转换为目录键。
两个函数均按匹配单元返回哈希；例如粒度为 64 时，取第二项代表位置 128。
接入方仅登记实际保存的项，并按设备观测顺序更新。`replace_snapshot` 会整体替换该实例的记录；
处理单块淘汰事件时，应发布淘汰后仍然保留的完整集合。实例重启时调用 `reset`。
状态目录收到快照前返回零命中；推理完成历史本身无法证明某个中间状态可恢复。

对于混合或递归模型，宿主在推理成功后调用
`directory.record_completed(instance_id, tokens, salt)`。当所选模型的候选实例都没有可确认
命中且原评分相同时，默认路由优先选择最近成功处理过相同完整输入的实例。比较范围包含最后一个
token 和 salt。该记录仅用于选设备，预计和确认的命中数仍按快照计算。每实例默认保留最多
4096 条，300 秒后过期；实例重置或完整快照更新会清除旧记录。

**普通全注意力目录的历史估算**

查询从第一个块开始，逐块检查该实例的缓存快照和有效历史，遇到第一个缺失块即停止。
最后一个输入 token 留给引擎计算下一个 token 的预测分数。长度为 `N` 的输入最多可计入
`max(N - 1, 0) // block_size` 个完整块。

| 目录操作 | 对后续查询的影响 |
|---|---|
| `record_completed(instance, tokens, salt)` | 将成功处理过的完整块记为历史估计。默认每个实例最多保留 4096 条历史哈希，最后一次观测超过或达到 300 秒后，查询将其视为过期。 |
| `replace_snapshot(instance, reusable_hashes)` | 以该实例的完整可复用前缀哈希集合替换旧快照，并清除该实例的历史估计。上报方须使用目录兼容的哈希格式，按观测顺序更新。 |
| `reset(instance)` | 清除该实例的快照和历史；设备重启或模型重新加载后由宿主调用。 |

`estimated_tokens` 是由快照或有效历史支持的最长连续前缀；
`confirmed_tokens` 是其中从开头连续得到快照支持的长度。“确认”对应最近一次快照时刻。
引擎可能随后淘汰块，实际命中应以推理反馈为准。

### 3. 选择预计剩余输入最少的实例

对每个候选计算 `剩余输入 token = 该实例的输入 token 数 − estimated_tokens`，
优先选剩余量最小的实例。剩余量相同时选 `confirmed_tokens` 较多的实例。模型间平局按注册顺序；
同模型平局时适用上面的完整重复规则，其余平局按注册顺序选择。
例如输入 205 个 token，块大小为 64，A 的前三块均命中，B 只命中第一块，
则 A、B 分别还需计算 13 和 141 个输入 token，路由返回 A。

这是对模型读取输入阶段（prefill）工作量的估计。排序未计入设备速度、排队时间、生成长度或模型质量。
接入方在注册部署时确定可参与这类请求的模型集合。不同模型每个 token 的计算代价可能不同，
因此跨模型排序表示预计待处理的 token 数最少。现有策略也不会根据问题内容预测哪个模型回答得最好。
没有符合条件的实例时，`route()` 抛出 `ValueError`。

## 独立测试

在包含该包的目录运行独立测试：

```sh
python -m unittest discover -s vllm_apc/tests
```

## 真机实验与验证范围

在本文件所在目录执行以下命令，将 URL 替换为已启动的 Splash 服务地址：

```sh
python run_smoke.py --url http://127.0.0.1:18197 --device mac-mini --instance mac-splash --model unsloth/Qwen3.8-27B-GGUF
```

脚本从本目录的 `data/routing_example.json` 构造输入。`--model` 用于注册本次测试的部署。
路由阶段只传 query，选中后才把返回的模型 ID 发给生成接口。脚本使用
`/tokenize` 和 `/v1/completions` 接口执行两轮测试。每次运行独立写入
`data/runs/`，保存输入、路由选择、预计命中、引擎返回的 usage 和生成文本。
原始历史实验产物保留在 RouterBench 的 `vllm_apc/data/` 中。上述路径均相对于模块文件定位。

需要检查前缀中途分叉或两台设备的选择时，从**包含 `vllm_apc/` 的父目录**运行下面对应的命令。
URL 是示例，请替换为可访问的服务地址。双机实验需要两个缓存互相独立、部署同一模型的服务；
脚本只预热 B，再将待测输入分别送给 A 和 B，读取各自实际的 `cached_tokens`。

```sh
python -m vllm_apc.hybrid_smoke --url http://127.0.0.1:18197 --device mac-mini --model unsloth/Qwen3.8-27B-GGUF
python -m vllm_apc.dual_smoke --a http://127.0.0.1:18313 --b http://127.0.0.1:18305 --model unsloth/Qwen3.8-27B-GGUF
```

| 已验证的场景 | 观测结果 |
|---|---|
| 单实例重复请求 | 输入 205 个 token，两轮历史估计和引擎实际命中都分别为 0、192。[单机记录](../../../../../vllm_apc/data/runs/20261203-mac-splash.json) |
| 混合模型前缀分叉 | 两个输入共享前 163 个 token。按 64-token 块估计可复用 128 个，Splash 实际回报 0。该部署对本次探测的快照和命中查询路径返回 404，实验未取得引擎的状态检查点。[分叉实验](../../../../../vllm_apc/data/runs/hybrid-mac-889c597d4b78489db5fafd1972be3617.json) |
| 混合模型双机路由 | 完整重复时默认路由选 B，A/B 实际命中 0/224。分叉时按注册顺序选 A，两端均命中 0。该实验验收的是无快照时的回退选择。[默认路由验收](../../../../../vllm_apc/data/runs/dual-mac-a25867369490484cb76000e79f89a206.json) |
| 纯递归模型的稀疏检查点 | 单元测试构造 A 保留位置 64、B 释放 64 但保留 128 的快照。前 128 个 token 相同则选 B，从第 65 个 token 分叉则选 A。此项采用构造快照，尚无纯递归模型真机记录。[测试用例](tests/test_state_directory.py) |
