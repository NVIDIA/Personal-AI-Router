# weights/

Trained quality bundles (git-ignored). One folder per trained model:

```
<name>/
  model.pt    prompt encoder + per-model latent vectors and biases
  meta.json   model list and order, embedding model, hyper-parameters, seed,
              training-data fingerprint, average completion tokens per model, api_version
```

Train: `python -m mf_router train --config mf_router/configs/train/mmlu.yaml`

Use from another module:

```python
import mf_router
predictor = mf_router.load("mf_router/weights/mmlu_r64")
scores = predictor.predict_quality(["query"], candidates=["qwen3.8-27b"])
```
