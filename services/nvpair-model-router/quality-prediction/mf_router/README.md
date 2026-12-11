# mf_router — MF 质量路由模块

`mf_router` 是 RouterBench 的质量预测子模块。它用历史答题记录训练矩阵分解（MF）模型，学习共享的题目编码器和各候选模型的隐向量。给定新问题，模块可以返回每个候选模型的预测质量，也可以按指定策略选出模型。

## 阅读目录

1. [模块概览](#模块概览)
   - [工作流程](#工作流程)
   - [文件与目录](#文件与目录)
2. [快速开始](#快速开始)
   - [训练与评估](#训练与评估)
   - [MMLU 示例结果](#mmlu-示例结果)
3. [接口定义与调用](#接口定义与调用)
   - [北向 Python 接口](#北向-python-接口)
   - [北向 HTTP 接口](#北向-http-接口)
   - [批量选模](#批量选模)
   - [南向模型接口](#南向模型接口)
4. [配置与扩展](#配置与扩展)
   - [配置文件](#配置文件)
   - [打分策略](#打分策略)
   - [新增模型后的训练与评估](#新增模型后的训练与评估)
5. [测试](#测试)
6. [已知限制](#已知限制)
7. [参考文档](#参考文档)

## 模块概览

### 工作流程

```text
历史题目 + 各模型的实际得分
  └─ train → MF 权重包

新问题的文本嵌入 + MF 权重包
  └─ 预测 → 每个候选模型的质量分数
             ├─ Python / HTTP → 返回质量矩阵
             └─ route → 按策略选出模型
```

`quality` 直接使用预测分数；其他策略还会考虑成本或延迟。参数见[打分策略](#打分策略)。

### 文件与目录

以下路径以 `mf_router/` 为起点。

```text
mf_router/
├── __init__.py     导出 Python 公共接口
├── __main__.py     启动 python -m mf_router
├── api.py          加载预测器，按候选模型返回质量分数
├── cli.py          解析命令行参数，调用各功能入口
├── train.py        训练质量模型并保存权重包
├── evaluate.py     对照实际得分评估路由策略和单模型基线
├── serving.py      提供 HTTP 健康检查和质量预测接口
├── config.py       解析训练和打分配置
├── registry.py     读取模型池、价格、速度和调用端点
├── weights.py      读写模型参数和元数据
├── errors.py       定义模块异常
├── configs/        存放模型池配置 models.yaml
│   └── train/      各训练任务的 YAML 配置
├── core/           MF 模型、打分策略和数据集划分算法
├── data/           数据读写、格式校验、旧数据导入和文本嵌入
├── datasets/       本地训练与评估数据
│   ├── <数据集>/   题目表、模型作答记录和 splits/ 划分文件
│   └── cache/      已计算的文本嵌入
├── llm/            调用候选模型、采集作答、判分和测速
├── weights/        训练产物，每个权重包内有 model.pt 和 meta.json
├── results/        评估产物，按权重名称保存策略和基线 CSV
├── tests/          算法、数据、接口、服务和历史一致性测试
└── docs/           模块设计、数据格式和 API 参考
    └── reports/    路由与多目标评分实验报告
```

## 快速开始

从仓库根目录运行以下命令。当前验证环境为 Python 3.12；Windows PowerShell 可用
`.\.venv\Scripts\Activate.ps1` 激活仓库环境。代码块中的多行 shell 命令采用 Bash 语法。
训练和评估使用 PyTorch、NumPy、pandas、PyYAML、sentence-transformers 和 Parquet 读写引擎。
当前仓库的 `requirements.txt` 未列出 pyarrow，如果环境中缺少它，可运行 `python -m pip install pyarrow`。

如果已有权重包，并且本机可加载对应的嵌入模型，可以直接从[接口定义与调用](#接口定义与调用)开始。

### 训练与评估

1. **导入数据**。如果本地已有 `mf_router/datasets/mmlu/queries.parquet`、`executions.parquet`
   和 `splits/legacy_70_30.json`，可直接训练。首次使用旧版数据时，先准备下面命令引用的本地文件。
   `--cache-from` 可省略；未命中缓存的题目需要用嵌入模型计算向量。

   ```bash
   python -m mf_router import --src data/smoke_mmlu_edge_0shot.pkl --name mmlu \
       --cache-from data/embedding_cache_all-MiniLM-L6-v2.pkl --key-dir data/mmlu_key
   ```

   `--key-dir` 用官方答案文件给每道题填上参考答案 `gold`，给新模型采集时判分要用。

2. **训练**。使用 MMLU 示例配置训练，权重写入 `mf_router/weights/mmlu_r64/`。

   ```bash
   python -m mf_router train --config mf_router/configs/train/mmlu.yaml
   # final loss 0.157697 | 2100 training queries | 12 models
   ```

3. **评估**。在留出的 900 道题上，用真实的对错记录衡量路由效果：

   ```bash
   python -m mf_router evaluate --weights mf_router/weights/mmlu_r64 --wtp-sweep
   ```

   默认结果写入 `mf_router/results/mmlu_r64/`。`--wtp-sweep` 会额外比较不同支付意愿下的路由结果。

### MMLU 示例结果

| 策略 | 准确率 | 900 题总费用（美元） | 路由到 |
|---|---|---|---|
| `quality`：只看预测质量 | 0.8633 | 0.0652 | qwen 872、gpt-4 22、mixtral 6 |
| `multi_objective`：质量 0.6 / 延迟 0.2 / 成本 0.2 | 0.8544 | 0.0244 | qwen 758、gpt-3.5 134、mixtral 8 |
| 最强单模型（qwen3.8-27b） | 0.8633 | 0 | — |

费用取自验证集里的模型作答记录；本例中 qwen3.8-27b 的记录费用为 0。完整实验见[综合测试报告](docs/reports/MF路由综合测试报告.md)。

## 接口定义与调用

以 `mf_router` 为界，**北向**是上层调度器调用本模块获取预测质量，**南向**是本模块的采集或测速工具调用候选模型获取真实作答。在线预测只需嵌入模型和 MF 权重；上层调度器拿到分数后自行决定是否请求候选模型生成答案。

### 北向 Python 接口

```python
import mf_router

predictor = mf_router.load("mf_router/weights/mmlu_r64")   # 不需要 datasets/
scores = predictor.predict_quality(
    ["Solve x^2 = 4.", "Write a haiku."],
    candidates=["qwen3.8-27b", "gpt-3.5-turbo-1106"],       # 省略则返回全部模型
)
scores.models    # ['qwen3.8-27b', 'gpt-3.5-turbo-1106']
scores.matrix    # float32 数组，形状 (2, 2)
scores.to_df()   # 转成 DataFrame，列名是模型名
```

省略 `candidates` 时按权重包中的模型顺序返回各列，显式传入时按请求顺序去重。质量矩阵的每行对应一条输入，每列对应 `scores.models` 中同位置的模型。HTTP 接口也按相同顺序返回得分，响应格式和错误处理见 [API 文档](docs/API.md)。

### 北向 HTTP 接口

```bash
python -m mf_router serve --weights mf_router/weights/mmlu_r64 --port 8200
```

保持服务运行，在另一个 Bash 终端中查询：

```bash
curl localhost:8200/health
curl -X POST localhost:8200/v1/quality -H "Content-Type: application/json" \
     -d '{"queries": ["What is the capital of France?"], "candidates": ["qwen3.8-27b"]}'
```

成功响应包含 `models`、`scores` 和 `api_version`。`scores[i][j]` 对应第 `i` 条问题在 `models[j]` 上的预测质量。

### 批量选模

将问题写入 UTF-8 文件 `prompts.txt`，每行一条。从仓库根目录运行：

```bash
python -m mf_router route --weights mf_router/weights/mmlu_r64 --input prompts.txt --policy quality
```

结果写入输入文件旁的 `prompts_decisions.csv`。`model` 列是选中的模型，各模型名对应的列是预测质量。省略 `--policy` 时，使用权重包中保存的策略。

### 南向模型接口

采集和测速通过 `LLMClient.complete(prompt, **options) -> Completion` 调用一个候选模型。默认客户端向 `{base_url}/chat/completions` 发送 POST，请求体包含服务端模型名 `model` 和用户消息 `messages`，可附带 `max_tokens` 等生成参数。返回对象的 `text` 是回答正文，`error` 记录调用错误，token 用量和耗时等字段按可用情况填充。

例如，假设模型服务监听在本机 8000 端口，把 `MODEL_ID` 换成该服务接受的模型标识：

```python
from mf_router.llm.client import OpenAICompatibleClient

client = OpenAICompatibleClient(base_url="http://localhost:8000/v1", model="MODEL_ID")
reply = client.complete("What is the capital of France?", max_tokens=32)
print(reply.error or reply.text)
```

批量采集时，把端点配置在 `configs/models.yaml`，再按[新增模型后的训练与评估](#新增模型后的训练与评估)中的示例运行 `collect`。自定义客户端的协议见 [API 文档](docs/API.md)。

## 配置与扩展

### 配置文件

- `configs/models.yaml`：模型池。每个模型的价格（每 token 单价、每次请求费用）、
  速度（prefill / decode token 每秒）和调用端点。
- `configs/train/<名字>.yaml`：训练配置。数据集、数据划分、嵌入模型、
  `rank`、`encoder`、学习率、epoch 数、随机种子，以及随权重保存的默认打分策略。
  命令行可以用 `--override rank=32 name=mmlu_r32` 覆盖任意一项。

训练配置里的 `registry`、`datasets_dir`、`weights_dir` 和 `cache_path` 以 `mf_router/` 为相对路径起点。两种文件的完整字段见 [docs/数据格式.md](docs/数据格式.md)。

### 打分策略

| 策略 | 如何为每条问题选模型 | 相关参数 |
|---|---|---|
| `quality` | 预测质量最高的模型 | 无 |
| `wtp` | 支付意愿为正时，选 `预测质量 × 支付意愿 − 决策成本` 最大的模型；否则选预测质量最高的模型 | `willingness_to_pay` |
| `multi_objective` | 质量、延迟、成本三项加权和最高的模型 | `w_quality`、`w_latency`、`w_cost` |

### 新增模型后的训练与评估

以扩充 MMLU 模型池为例，每个新模型各采集一次作答，已有模型的记录继续使用。全部作答合并后，为整个模型池训练一次 MF 路由器。以下命令从仓库根目录执行。

1. **注册新模型。** 在 [models.yaml](configs/models.yaml) 中为每个模型添加唯一的 `name`、价格、速度和端点。采集命令使用 `name` 查找配置；`endpoint.model` 填服务端实际接受的模型标识。

2. **逐个采集并合并作答。** MMLU 的 `letter` 判分器使用题目的参考答案 `gold`。将下列名称替换为已注册的模型名，在 PowerShell 中运行：

   ```powershell
   foreach ($model in @("model-a", "model-b", "model-c")) {
       python -m mf_router collect --dataset mmlu --model $model --grader letter --merge
       if ($LASTEXITCODE -ne 0) { break }
   }
   ```

   默认每个模型作答全部 3,000 道题，覆盖 2,100 道训练题和 900 道验证题。`--merge` 按题目 ID 和模型名更新 `executions.parquet`。检查每次采集输出的 `failed` 数量；修复端点后可重跑同一命令，复用成功记录。若自行采集的作答已按[数据格式](docs/数据格式.md)合并并判分，可直接进入训练。

3. **训练扩充后的模型池。** 沿用原配置和数据划分，用新名称保存权重，以便保留原模型池作对照：

   ```powershell
   python -m mf_router train --config mf_router/configs/train/mmlu.yaml --override name=mmlu_r64_expanded
   python -m mf_router info --weights mf_router/weights/mmlu_r64_expanded
   ```

   检查输出的 `models` 是否包含所有新增名称。每个新模型都需要在训练划分中有有效得分。

4. **在相同验证集上比较新旧权重。** 下面两次评估均使用上述 900 道验证题：

   ```powershell
   python -m mf_router evaluate --weights mf_router/weights/mmlu_r64 --part val
   python -m mf_router evaluate --weights mf_router/weights/mmlu_r64_expanded --part val
   ```

   对照 `mf_router/results/mmlu_r64/` 和 `mf_router/results/mmlu_r64_expanded/`。先看 `evaluate_policies.csv` 的 `unexecuted`：若大于 0，说明部分被选中的模型缺少有效得分，这些题在路由准确率中按答错计入。再比较同一策略的准确率（`accuracy`）、总费用（`cost`）和各模型被选中的次数（`mix`）。要查看新模型单独答题的表现，读扩充后目录中的 `evaluate_baselines.csv`。

## 测试

```bash
python -m unittest discover -s mf_router/tests -t .
```

其中 `test_legacy_parity.py` 的 6 项历史对照测试需要仓库根目录下的
`data/smoke_mmlu_edge_0shot.pkl`、`data/embedding_cache_all-MiniLM-L6-v2.pkl`
以及可导入的旧实现。缺少这些前提时会自动跳过。`test_llm_serving.py` 使用本地模拟 HTTP 后端。

## 已知限制

- 默认使用 `all-MiniLM-L6-v2` 在本地计算文本嵌入。缓存命中时直接复用向量；需要计算新向量时，须能加载嵌入模型。离线训练可在 YAML 中设置 `embedding_path`，Python 推理可在 `load()` 时传入兼容的 `embedder`。
- `collect` 只支持 OpenAI 兼容的 `/chat/completions` 接口。`mlx_lm.server` 要求请求里的
  `model` 与启动时的模型路径一致，所以 `models.yaml` 的 `endpoint.model` 要填模型路径。
- HTTP 服务基于 Python 标准库，适合内网调用，不是生产级服务器。

## 参考文档

- [docs/设计.md](docs/设计.md)：模块边界、分层、算法、打分策略、可替换的部分
- [docs/数据格式.md](docs/数据格式.md)：数据表、划分、配置文件、权重包、结果文件
- [docs/API.md](docs/API.md)：Python 接口、HTTP 接口、扩展协议、命令行一览
- [多目标评分实验](docs/reports/MF多目标评分实验.md)：质量、成本和延迟权重对路由结果的影响
