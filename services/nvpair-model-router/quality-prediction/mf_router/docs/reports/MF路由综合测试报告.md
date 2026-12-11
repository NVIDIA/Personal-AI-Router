# MF 路由综合测试报告

## 1. 实验范围

本报告汇总当前 RouterBench 中 MF 路由实验。主结果采用加入免费端侧模型 `qwen3.8-27b` 后的六个数据集验证结果。原始评测文件位于 [`data/eval_results/`](D:/chengsi/routerbench/data/eval_results)。

## 2. 数据集与划分

| 数据集 | 任务类型 | 样本规模（约） | 划分 |
|---|---|---:|---|
| MMLU | 多学科知识选择题 | 3000 | 70% 训练 / 30% 验证 |
| GSM8K | 小学数学文字题 | 2000 | 70% 训练 / 30% 验证，数值答案重判 |
| MBPP | Python 编程题 | 427 | 70% 训练 / 30% 验证，代码执行判分 |
| Winogrande | 常识和代词指代选择题 | 约 1267 | 70% 训练 / 30% 验证 |
| ARC-Challenge | 科学知识挑战型选择题 | 约 1470 | 70% 训练 / 30% 验证 |
| HellaSwag | 常识情境续写选择题 | 3000 | 70% 训练 / 30% 验证 |

训练数据用于学习 MF 的 prompt 和模型表现关系；验证集只用于最终评测，没有用于训练。Prompt embedding 使用 `all-MiniLM-L6-v2`。

## 3. 质量评测

质量是验证集平均正确率：

```text
performance = 正确样本数 / 验证集样本数
```

MMLU、Winogrande、ARC-Challenge 和 HellaSwag 使用官方 gold 选项判分；GSM8K 提取最终数值并与标准答案比较；MBPP 执行生成代码并运行测试用例。质量是客观自动判分结果，不使用 LLM judge，但不反映部分正确或解题过程质量。

### 只看质量时的最强单模型

| 数据集 | 最强模型 | 质量 | 次强模型 | 次强质量 | 领先幅度 |
|---|---|---:|---|---:|---:|
| MMLU | **qwen3.8-27b** | **86.33%** | GPT-4 | 79.67% | **+6.66pp** |
| GSM8K | **qwen3.8-27b** | **98.50%** | Claude-v2 | 90.83% | **+7.67pp** |
| MBPP | **qwen3.8-27b** | **70.54%** | GPT-4 | 68.99% | **+1.55pp** |
| Winogrande | **qwen3.8-27b** | **88.98%** | GPT-4 | 82.41% | **+6.57pp** |
| ARC-Challenge | **qwen3.8-27b** | **96.83%** | GPT-4 | 95.92% | **+0.91pp** |
| HellaSwag | **qwen3.8-27b** | **90.56%** | GPT-4 | 83.78% | **+6.78pp** |

## 4. 成本与质量

固定单模型的完整质量/成本表见 [`data/baseline/single_model_baselines_edge.csv`](D:/chengsi/routerbench/data/baseline/single_model_baselines_edge.csv)。成本是该模型回答整个验证集产生的 prompt、completion 和 request 成本总和。

MF 使用 rank=16/64、线性 encoder、学习率 0.001、200 epochs，并对 WTP 做多点扫描。加入 Qwen 后的代表性 MF 结果如下：

| 数据集 | always-Qwen | MF 代表性最佳点 | Oracle |
|---|---:|---:|---:|
| MMLU | 0.8633 / $0 | 0.8633 / $0 | 0.9767 |
| GSM8K | 0.9850 / $0 | 0.9850 / $0 | 0.9950 |
| MBPP | 0.7054 / $0 | 0.7054 / $0 | 0.8062 |
| Winogrande | 0.8898 / $0 | 0.8898 / $0 | 1.0000 |
| ARC-Challenge | 0.9683 / $0 | 0.9728 / $0.0367 | 0.9932 |
| HellaSwag | 0.9056 / $0 | 0.9078 / $0.0780 | 0.9933 |

Oracle 是逐题查看所有模型真实正确性后的上限，不是可部署路由器。

## 5. 三个维度：质量、成本、延时

完整三维明细见 [`data/baseline/model_3d_performance.csv`](D:/chengsi/routerbench/data/baseline/model_3d_performance.csv)。每行包含数据集、模型、质量、总成本、Prefill tok/s 和 Decode tok/s。

延时数据需要区分来源：

- `qwen3.8-27b` 的 Prefill 367.8 tok/s、Decode 70.6 tok/s 是 14 条真实 RouterBench prompt 的实测中位数，明细见 [`data/qwen27b_speed_measurement.csv`](D:/chengsi/routerbench/data/qwen27b_speed_measurement.csv)。
- 其他模型的速度是 `mf_multi_objective_eval.py` 中用于相对排名的量级估计，不是统一环境下的实测端到端延时。因此三维表中的质量和成本是实际验证集统计值，延时只有 Qwen 具备直接实测依据。

## 6. 原始数据位置

- 总体数据：[`data/routerbench_0shot.pkl`](D:/chengsi/routerbench/data/routerbench_0shot.pkl)
- 各数据集数据：`data/smoke_{mmlu,gsm8k,mbpp,winogrande,arc-challenge,hellaswag}_0shot.pkl`
- 加入 Qwen 后的数据：对应的 `*_edge_0shot.pkl`
- 参考答案和重判数据：`data/mmlu_key/`、`data/gsm8k_key/`、`data/mbpp_key/`、`data/mc_key/`

## 7. 完整三维明细表

下表列出每个数据集、每个模型的质量、验证集总成本和延时吞吐。Prefill/Decode 是模型级数据，因此在不同数据集行中重复出现。

| 数据集 | 模型 | 质量 | 总成本（美元） | Prefill tok/s | Decode tok/s | 延时数据来源 |
|---|---|---:|---:|---:|---:|---|
| mbpp | WizardLM/WizardLM-13B-V1.2 | 42.64% | 0.0105 | 2,200.0 | 70.0 | rough rank estimate |
| mbpp | claude-instant-v1 | 58.14% | 0.0626 | 3,500.0 | 110.0 | rough rank estimate |
| mbpp | claude-v1 | 56.59% | 0.5255 | 2,200.0 | 45.0 | rough rank estimate |
| mbpp | claude-v2 | 63.57% | 0.7451 | 2,000.0 | 36.0 | rough rank estimate |
| mbpp | gpt-3.5-turbo-1106 | 61.24% | 0.0432 | 3,000.0 | 85.0 | rough rank estimate |
| mbpp | gpt-4-1106-preview | 68.99% | 1.2061 | 2,500.0 | 42.0 | rough rank estimate |
| mbpp | meta/code-llama-instruct-34b-chat | 52.71% | 0.0204 | 1,400.0 | 45.0 | rough rank estimate |
| mbpp | meta/llama-2-70b-chat | 37.21% | 0.0374 | 1,200.0 | 25.0 | rough rank estimate |
| mbpp | mistralai/mistral-7b-chat | 40.31% | 0.0063 | 4,000.0 | 150.0 | rough rank estimate |
| mbpp | mistralai/mixtral-8x7b-chat | 51.16% | 0.0220 | 2,800.0 | 75.0 | rough rank estimate |
| mbpp | qwen3.8-27b | 70.54% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| mbpp | zero-one-ai/Yi-34B-Chat | 39.53% | 0.0309 | 1,500.0 | 50.0 | rough rank estimate |
| mmlu | WizardLM/WizardLM-13B-V1.2 | 44.11% | 0.0373 | 2,200.0 | 70.0 | rough rank estimate |
| mmlu | claude-instant-v1 | 58.11% | 0.1002 | 3,500.0 | 110.0 | rough rank estimate |
| mmlu | claude-v1 | 66.00% | 1.0016 | 2,200.0 | 45.0 | rough rank estimate |
| mmlu | claude-v2 | 62.11% | 1.0017 | 2,000.0 | 36.0 | rough rank estimate |
| mmlu | gpt-3.5-turbo-1106 | 67.00% | 0.1245 | 3,000.0 | 85.0 | rough rank estimate |
| mmlu | gpt-4-1106-preview | 79.67% | 1.2578 | 2,500.0 | 42.0 | rough rank estimate |
| mmlu | meta/code-llama-instruct-34b-chat | 0.44% | 0.0965 | 1,400.0 | 45.0 | rough rank estimate |
| mmlu | meta/llama-2-70b-chat | 1.89% | 0.1119 | 1,200.0 | 25.0 | rough rank estimate |
| mmlu | mistralai/mistral-7b-chat | 24.11% | 0.0249 | 4,000.0 | 150.0 | rough rank estimate |
| mmlu | mistralai/mixtral-8x7b-chat | 63.67% | 0.0746 | 2,800.0 | 75.0 | rough rank estimate |
| mmlu | qwen3.8-27b | 86.33% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| mmlu | zero-one-ai/Yi-34B-Chat | 64.56% | 0.0990 | 1,500.0 | 50.0 | rough rank estimate |
| hellaswag | WizardLM/WizardLM-13B-V1.2 | 33.11% | 0.0573 | 2,200.0 | 70.0 | rough rank estimate |
| hellaswag | claude-instant-v1 | 61.67% | 0.1543 | 3,500.0 | 110.0 | rough rank estimate |
| hellaswag | claude-v1 | 57.44% | 1.5360 | 2,200.0 | 45.0 | rough rank estimate |
| hellaswag | claude-v2 | 61.78% | 1.5367 | 2,000.0 | 36.0 | rough rank estimate |
| hellaswag | gpt-3.5-turbo-1106 | 60.11% | 0.1922 | 3,000.0 | 85.0 | rough rank estimate |
| hellaswag | gpt-4-1106-preview | 83.78% | 1.9319 | 2,500.0 | 42.0 | rough rank estimate |
| hellaswag | meta/code-llama-instruct-34b-chat | 19.89% | 0.1483 | 1,400.0 | 45.0 | rough rank estimate |
| hellaswag | meta/llama-2-70b-chat | 54.44% | 0.1715 | 1,200.0 | 25.0 | rough rank estimate |
| hellaswag | mistralai/mistral-7b-chat | 23.67% | 0.0382 | 4,000.0 | 150.0 | rough rank estimate |
| hellaswag | mistralai/mixtral-8x7b-chat | 41.89% | 0.1146 | 2,800.0 | 75.0 | rough rank estimate |
| hellaswag | qwen3.8-27b | 90.56% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| hellaswag | zero-one-ai/Yi-34B-Chat | 74.67% | 0.1522 | 1,500.0 | 50.0 | rough rank estimate |
| gsm8k | WizardLM/WizardLM-13B-V1.2 | 55.67% | 0.0956 | 2,200.0 | 70.0 | rough rank estimate |
| gsm8k | claude-instant-v1 | 78.67% | 0.3534 | 3,500.0 | 110.0 | rough rank estimate |
| gsm8k | claude-v1 | 88.33% | 2.9947 | 2,200.0 | 45.0 | rough rank estimate |
| gsm8k | claude-v2 | 90.83% | 3.6661 | 2,000.0 | 36.0 | rough rank estimate |
| gsm8k | gpt-3.5-turbo-1106 | 76.33% | 0.3171 | 3,000.0 | 85.0 | rough rank estimate |
| gsm8k | gpt-4-1106-preview | 85.00% | 5.1665 | 2,500.0 | 42.0 | rough rank estimate |
| gsm8k | meta/code-llama-instruct-34b-chat | 39.83% | 0.2016 | 1,400.0 | 45.0 | rough rank estimate |
| gsm8k | meta/llama-2-70b-chat | 53.67% | 0.2348 | 1,200.0 | 25.0 | rough rank estimate |
| gsm8k | mistralai/mistral-7b-chat | 37.17% | 0.0555 | 4,000.0 | 150.0 | rough rank estimate |
| gsm8k | mistralai/mixtral-8x7b-chat | 56.50% | 0.1600 | 2,800.0 | 75.0 | rough rank estimate |
| gsm8k | qwen3.8-27b | 98.50% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| gsm8k | zero-one-ai/Yi-34B-Chat | 58.67% | 0.2306 | 1,500.0 | 50.0 | rough rank estimate |
| arc | WizardLM/WizardLM-13B-V1.2 | 60.32% | 0.0116 | 2,200.0 | 70.0 | rough rank estimate |
| arc | claude-instant-v1 | 82.09% | 0.0313 | 3,500.0 | 110.0 | rough rank estimate |
| arc | claude-v1 | 87.76% | 0.3132 | 2,200.0 | 45.0 | rough rank estimate |
| arc | claude-v2 | 87.30% | 0.3132 | 2,000.0 | 36.0 | rough rank estimate |
| arc | gpt-3.5-turbo-1106 | 83.45% | 0.0392 | 3,000.0 | 85.0 | rough rank estimate |
| arc | gpt-4-1106-preview | 95.92% | 0.3965 | 2,500.0 | 42.0 | rough rank estimate |
| arc | meta/code-llama-instruct-34b-chat | 41.95% | 0.0300 | 1,400.0 | 45.0 | rough rank estimate |
| arc | meta/llama-2-70b-chat | 73.70% | 0.0348 | 1,200.0 | 25.0 | rough rank estimate |
| arc | mistralai/mistral-7b-chat | 40.14% | 0.0077 | 4,000.0 | 150.0 | rough rank estimate |
| arc | mistralai/mixtral-8x7b-chat | 85.26% | 0.0232 | 2,800.0 | 75.0 | rough rank estimate |
| arc | qwen3.8-27b | 96.83% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| arc | zero-one-ai/Yi-34B-Chat | 88.21% | 0.0306 | 1,500.0 | 50.0 | rough rank estimate |
| winogrande | WizardLM/WizardLM-13B-V1.2 | 53.28% | 0.0058 | 2,200.0 | 70.0 | rough rank estimate |
| winogrande | claude-instant-v1 | 63.25% | 0.0159 | 3,500.0 | 110.0 | rough rank estimate |
| winogrande | claude-v1 | 63.52% | 0.1588 | 2,200.0 | 45.0 | rough rank estimate |
| winogrande | claude-v2 | 65.62% | 0.1589 | 2,000.0 | 36.0 | rough rank estimate |
| winogrande | gpt-3.5-turbo-1106 | 59.32% | 0.0201 | 3,000.0 | 85.0 | rough rank estimate |
| winogrande | gpt-4-1106-preview | 82.41% | 0.2054 | 2,500.0 | 42.0 | rough rank estimate |
| winogrande | meta/code-llama-instruct-34b-chat | 39.37% | 0.0151 | 1,400.0 | 45.0 | rough rank estimate |
| winogrande | meta/llama-2-70b-chat | 47.51% | 0.0175 | 1,200.0 | 25.0 | rough rank estimate |
| winogrande | mistralai/mistral-7b-chat | 52.76% | 0.0039 | 4,000.0 | 150.0 | rough rank estimate |
| winogrande | mistralai/mixtral-8x7b-chat | 53.81% | 0.0117 | 2,800.0 | 75.0 | rough rank estimate |
| winogrande | qwen3.8-27b | 88.98% | 0.0000 | 367.8 | 70.6 | live median (14 prompts) |
| winogrande | zero-one-ai/Yi-34B-Chat | 61.94% | 0.0154 | 1,500.0 | 50.0 | rough rank estimate |

## 8. 评测配置与口径补充

### 8.1 验证集实际规模

报告中的训练/验证比例是约 70/30；当前主要 edge 结果对应的验证样本数为：MMLU 900、GSM8K 600、MBPP 129、Winogrande 381、ARC-Challenge 441、HellaSwag 900。不同结果文件可能因为 smoke 子集或重判版本不同而存在少量差异，应以 CSV 中实际行数为准。

### 8.2 候选模型池与对照路由器

候选模型池包含 WizardLM-13B、Mistral-7B、Mixtral-8x7B、Claude Instant、Claude v1、Claude v2、GPT-3.5、GPT-4、Llama-2-70B、Code Llama-34B、Yi-34B 和 Qwen3.8-27B。除 MF 外，原始评测还运行了 KNN、MLP 和 SVM 路由器；这些路由器的全部 WTP 扫描结果保存在各数据集的 `eval_results-eval-*-val_split.csv` 中。

### 8.3 MF 的选择规则

MF 用 prompt embedding 和模型表现矩阵学习逐题性能预测。无成本权重时选择预测质量最高的模型；启用 WTP 时使用质量与成本的效用分数。当前 MF 主配置为 rank 16/64、线性 encoder、学习率 0.001、200 epochs。报告中的 MF 表格只列代表性点，原始 CSV 保留完整 WTP 扫描。

### 8.4 Oracle 的定义

Oracle 对每个验证样本使用真实正确性标签，选择答对该题的候选模型；多个模型都答对时选择成本最低者。如果所有模型都答错，该题计为错误。因而 Oracle 是候选模型池的逐题上限，不能作为线上可用路由器，也不能与 MF 的预测结果视为同一种方法。

### 8.5 成本与延时公式

成本按请求累计：

```text
total_cost = prompt_cost + completion_cost + request_cost
```

延时吞吐按 token 数除以阶段耗时：

```text
prefill_tps = prefill_tokens / 首 token 延时
decode_tps  = decode_tokens / 首 token 到生成结束延时
```

Qwen 的两个速度来自服务端 metrics；其他模型速度是用于相对排名的估计值，所以不能据此声称所有模型的真实端到端延时已经完成公平实测。

## 9. 结果解读与限制

1. 只看单模型质量时，Qwen 在六个数据集均排名第一；因此加入免费 Qwen 后，MF 的最优策略在多数数据集上退化为 always-Qwen。
2. Oracle 高于 always-Qwen 说明模型之间存在逐题互补，但不代表 MF 已经学会识别这些互补样本。
3. MBPP 的质量依赖统一代码执行判分，GSM8K 依赖最终数值抽取；这两类结果应与选择题结果分开理解。
4. 总成本随验证集规模、输出长度和当前价格配置变化，不能直接当作单请求成本。
5. 延时部分目前只有 Qwen 有 RouterBench 环境实测；若要比较真实延时，需要在同一硬件、同一并发、同一 prompt 集和同一缓存策略下重新测量全部模型。
6. 这些结论适用于当前模型池、价格、embedding、数据切分和 WTP 网格；更换其中任一项都应重新训练和评测。
