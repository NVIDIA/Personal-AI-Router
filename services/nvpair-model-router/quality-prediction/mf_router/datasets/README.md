# datasets/

Local data of the MF module (git-ignored). One folder per dataset:

```
<name>/
  queries.parquet        one row per prompt: sample_id, dataset, prompt, [model_input], [gold]
  executions.parquet     one row per (query, model) run: sample_id, model_name, response, correct, tokens, cost, timings, ...
  splits/
    legacy_70_30.json    the original RouterBench split (seed 42, 70/30) — reproduced bit-identically
    default.json         70/15/15 train/val/test, query-disjoint
cache/
  embeddings.pkl         {hash: vector} prompt embedding cache (hash = sha256(prompt + embedding model))
manifest.json            dataset -> source, sizes, models
```

Create a dataset from a legacy pickle:

```
python -m mf_router import --src data/smoke_mmlu_edge_0shot.pkl --name mmlu --cache-from data/embedding_cache_all-MiniLM-L6-v2.pkl
```

Create one from your own queries: write `queries.parquet` (columns above), then
`python -m mf_router collect --dataset <name> --model <model> --grader letter`.
