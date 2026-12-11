# mf_router API

对外只暴露 `mf_router` 包顶层的 5 个名字；其余模块是内部实现。

```python
import mf_router

mf_router.load                 # 权重目录 -> QualityPredictor
mf_router.QualityPredictor     # predict_quality(...)
mf_router.QualityScores        # .models, .matrix, .to_df()
mf_router.UnknownModelError   # 候选模型没有训练过的向量
mf_router.WeightsMismatchError # 权重包损坏 / 与代码或嵌入不匹配
```

两个异常都是 `mf_router.errors.MFError` 的子类。

## 1. Python 接口

### `mf_router.load(weights_dir, embedder=None, cache_path=None) -> QualityPredictor`

| 参数 | 说明 |
|---|---|
| `weights_dir` | `train` 输出的目录，如 `mf_router/weights/mmlu_r64`。不依赖 `datasets/` |
| `embedder` | 可选，任何满足 `Embedder` 协议的对象。缺省用权重里记录的 sentence-transformers 模型（首次会下载） |
| `cache_path` | 可选，给缺省嵌入器加一个磁盘缓存文件（pickle）。传了 `embedder` 时忽略 |

### `QualityPredictor.predict_quality(queries, candidates=None, on_unknown="raise") -> QualityScores`

| 参数 | 说明 |
|---|---|
| `queries` | 字符串列表（题目文本） |
| `candidates` | 可选，模型名列表，只返回这些模型的列，列顺序按这个列表 |
| `on_unknown` | `"raise"`（默认）：候选里有没训练过的模型就抛 `UnknownModelError`；`"skip"`：丢掉这些模型 |

### `QualityScores`

| 成员 | 说明 |
|---|---|
| `.models` | 模型名列表，`models[j]` 对应 `matrix` 的第 `j` 列 |
| `.matrix` | `float32` 数组，形状 `(n_queries, n_models)`，值是预测的对错概率 |
| `.to_df()` | 列名为模型名的 `DataFrame` |
| `len(scores)` | 题目数 |

### 其他

```python
predictor.models                          # 训练过的模型，列顺序
predictor.meta                            # 权重包 meta.json 的副本
predictor.predict_quality_from_embeddings(embeddings, candidates=None, on_unknown="raise")
                                          # 已有嵌入时跳过嵌入步骤；嵌入维度不对抛 WeightsMismatchError
```

### 例子：在其他模块里选模型

```python
import numpy as np
import mf_router

predictor = mf_router.load("mf_router/weights/mmlu_r64")
scores = predictor.predict_quality(["Solve x^2 = 4."])
best = scores.models[int(np.argmax(scores.matrix[0]))]     # 纯质量策略
```

带成本 / 延迟的决策（`wtp`、`multi_objective`）需要模型池的价格和速度，
用 `mf_router.core.scoring.route` + `mf_router.registry.ModelRegistry`，
或直接走命令行 `route` / 评估命令 `evaluate`。

## 2. HTTP 接口

```bash
python -m mf_router serve --weights mf_router/weights/mmlu_r64 --host 127.0.0.1 --port 8200
```

### `GET /health`

```json
{"status": "ok", "name": "mmlu_r64", "models": ["gpt-3.5-turbo-1106", "..."], "api_version": 1}
```

### `POST /v1/quality`

请求：

```json
{
  "queries": ["What is the capital of France?", "Solve x^2 = 4."],
  "candidates": ["qwen3.8-27b", "gpt-3.5-turbo-1106"],
  "on_unknown": "raise"
}
```

`candidates` 省略或为 `null` 表示全部模型；`on_unknown` 缺省为 `"raise"`。

响应 `200`：

```json
{
  "models": ["qwen3.8-27b", "gpt-3.5-turbo-1106"],
  "scores": [[0.398, 0.390], [0.352, 0.143]],
  "api_version": 1
}
```

`scores[i][j]` 是第 `i` 个题目在 `models[j]` 上的预测质量。

| 状态码 | 含义 |
|---|---|
| `400` | JSON 不合法、缺 `queries`、`queries` 不是列表 |
| `404` | 路径不存在 |
| `413` | 请求体超过 16 MB |
| `422` | `MFError`：候选模型没有训练过的向量等；响应体带 `"type"` |

错误响应体统一为 `{"error": "...", "type": "..."}`（`type` 仅 422 有）。

```bash
curl -X POST localhost:8200/v1/quality -H "Content-Type: application/json" \
     -d '{"queries": ["Solve x^2 = 4."], "candidates": ["qwen3.8-27b"]}'
```

## 3. 扩展协议

### `Embedder` — 换一种嵌入方式

```python
class Embedder(Protocol):
    name: str                                   # 写进 meta 的嵌入模型名
    def embed(self, prompts: Sequence[str]) -> np.ndarray: ...   # float32 (n, dim)
```

自己训练时用 `dim` 可以不是 384；加载已有权重时必须与权重一致（MMLU 权重是 384）。
默认实现 `mf_router.data.embed.SentenceTransformerEmbedder(model_name, local_path=None)`
和带磁盘缓存的 `CachedEmbedder(inner, cache_path)`。

### `LLMClient` — 接入别的模型服务

```python
class LLMClient(Protocol):
    name: str
    def complete(self, prompt: str, **options) -> Completion: ...
```

`Completion(text, prompt_tokens, completion_tokens, reasoning_tokens, ttft_s,
e2e_s, prefill_tps, decode_tps, error)`；`error` 为空串表示成功。
默认实现 `mf_router.llm.client.OpenAICompatibleClient(base_url, model)` 调用
`POST {base_url}/chat/completions`，5xx / 429 / 网络错误会重试，持续失败时
返回带 `error` 的 `Completion` 而不是抛异常（采集不会因单题失败中断）。

采集入口：`mf_router.llm.collect.collect(queries, spec, client, grader, gen_config, out_path, workers)`，
`spec` 是 `ModelRegistry` 里的 `ModelSpec`，也可以自己构造。

### `Grader` — 换一种判分

```python
def grade(self, response: str, query: dict) -> float: ...   # 1.0 / 0.0 / NaN
```

内置：`letter`（选项字母）、`number`（GSM8K 的 `#### 42`）、`exact`（精确匹配）、
`python`（执行 `tests` 里的断言，MBPP 用）。`query` 是 `queries` 表的一行。
每个判分器用 `requires` 声明需要的列（`gold` 或 `tests`）；`collect` 和 `grade_executions`
在这些列缺失或全空时抛出 `DataError`，不会调用模型。`letter` 也能读旧数据里
`"['\nC']"` 这种列表字面量形式的回答。

## 4. 命令行一览

| 命令 | 作用 | 调模型 |
|---|---|---|
| `import --src <pkl> --name <ds> [--cache-from <pkl>] [--key-dir <dir>]` | 旧 pickle → 表 + `legacy_70_30` 划分；`--key-dir` 用官方 MMLU 答案填 `gold` | 否 |
| `split --dataset <ds> --name <split> [--fractions 0.7 0.15 0.15] [--seed 42]` | 生成划分 | 否 |
| `train --config <yaml> [--override key=value ...]` | 训练并保存权重包 | 否 |
| `evaluate --weights <dir> [--part val\|test] [--wtp-sweep] [--quality-sweep] [--out <dir>]` | 策略 vs 真实结果 | 否 |
| `route --weights <dir> --input <txt\|json\|csv> [--policy ...] [--out <csv>]` | 对一批题目给出决策 | 否 |
| `serve --weights <dir> [--host] [--port]` | HTTP 服务 | 否 |
| `info --weights <dir>` | 打印权重包 meta | 否 |
| `collect --dataset <ds> --model <name> [--grader letter] [--gen '{"max_tokens": 32}'] [--workers 4] [--limit 100] [--merge] [--endpoint <url>]` | 运行一个模型，写入 `executions_<model>.parquet`；`--merge` 合并进数据集 | **是** |
| `grade --dataset <ds> --model <name> --grader <type>` | 重新判分该模型的已有回答 | 否 |
| `measure-speed --model <name> [--endpoint <url>] [--prompts 8] [--write]` | 测量 prefill / decode 速度；`--write` 才写回 `models.yaml` | **是** |

`--datasets-dir`、`--registry` 可覆盖默认路径（`mf_router/datasets`、`mf_router/configs/models.yaml`）。
