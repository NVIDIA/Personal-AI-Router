"""Command line: ``python -m mf_router <command>``.

Data / training / evaluation (self-contained, no model calls):
    import         legacy pickle -> queries + executions tables
    split          write a train/val/test split for a dataset
    train          fit a quality model, save a weights bundle
    evaluate       routing policies versus true outcomes on a split
    route          decisions for a file of prompts
    serve          POST /v1/quality
    info           print a weights bundle's meta

Model calls (the only commands that talk to a model):
    collect        run a model over a dataset's queries, grade, record
    grade          re-grade a model's executions
    measure-speed  measure a model's prefill / decode speed
"""

import argparse
import json
import sys
from pathlib import Path

import pandas as pd
import yaml

from . import __version__
from .config import PACKAGE_ROOT, ScoreConfig, TrainConfig
from .core import scoring
from .core.split import split_ids
from .data import io
from .data.embed import CachedEmbedder
from .data.legacy import attach_mmlu_gold, import_legacy_pickle
from .errors import MFError
from .evaluate import (
    baselines,
    evaluate_policies,
    evaluate_quality_sweep,
    evaluate_wtp_sweep,
    pool_scores,
    write_tables,
)
from .llm.client import OpenAICompatibleClient
from .llm.collect import collect, grade_executions
from .llm.graders import GRADERS, make_grader
from .llm.speed import measure_speed
from .registry import ModelRegistry
from .train import train
from .weights import read_meta

EMBEDDING_MODEL = "all-MiniLM-L6-v2"
LEGACY_SPLIT = "legacy_70_30"


def registry_path(args):
    return Path(
        getattr(args, "registry", None)
        or PACKAGE_ROOT / "configs" / "models.yaml"
    )


def cache_path(args):
    return Path(args.datasets_dir) / "cache" / "embeddings.pkl"


def load_predictor(args):
    from .api import load

    return load(args.weights, cache_path=cache_path(args))


def main(argv=None):
    parser = argparse.ArgumentParser(
        prog="mf_router",
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("--version", action="version", version=__version__)
    commands = parser.add_subparsers(dest="command", required=True)
    datasets = lambda parser: parser.add_argument(  # noqa: E731
        "--datasets-dir", default=str(PACKAGE_ROOT / "datasets")
    )

    p = commands.add_parser("import", help="legacy pickle -> tables")
    p.add_argument("--src", required=True)
    p.add_argument("--name", required=True)
    p.add_argument("--cache-from", help="legacy embedding cache to import")
    p.add_argument(
        "--key-dir",
        help="MMLU answer key dir (data/mmlu_key): fills the gold column",
    )
    datasets(p)
    p.set_defaults(run=_import)

    p = commands.add_parser("split", help="write a split")
    p.add_argument("--dataset", required=True)
    p.add_argument("--name", default="default")
    p.add_argument(
        "--fractions",
        nargs=3,
        type=float,
        default=[0.7, 0.15, 0.15],
        metavar=("TRAIN", "VAL", "TEST"),
    )
    p.add_argument("--seed", type=int, default=42)
    datasets(p)
    p.set_defaults(run=_split)

    p = commands.add_parser("train", help="fit and save a model")
    p.add_argument("--config", required=True)
    p.add_argument(
        "--override",
        nargs="*",
        default=[],
        metavar="KEY=VALUE",
        help="e.g. rank=32 name=mmlu_r32",
    )
    p.set_defaults(run=_train)

    p = commands.add_parser("evaluate", help="policies versus outcomes")
    p.add_argument("--weights", required=True)
    p.add_argument(
        "--part", default=None, help="split part (default: val, else test)"
    )
    p.add_argument("--out", default=None)
    p.add_argument("--wtp-sweep", action="store_true")
    p.add_argument("--quality-sweep", action="store_true")
    p.add_argument("--registry", default=None)
    datasets(p)
    p.set_defaults(run=_evaluate)

    p = commands.add_parser("route", help="decisions for prompts in a file")
    p.add_argument("--weights", required=True)
    p.add_argument(
        "--input",
        required=True,
        help=".txt (one per line), .json list or .csv",
    )
    p.add_argument("--out", default=None)
    p.add_argument(
        "--policy", choices=[*scoring.POLICIES, "config"], default="config"
    )
    p.add_argument("--willingness-to-pay", type=float, default=1.0)
    p.add_argument("--w-quality", type=float, default=0.6)
    p.add_argument("--w-latency", type=float, default=0.2)
    p.add_argument("--w-cost", type=float, default=0.2)
    p.add_argument("--min-quality", type=float, default=None)
    datasets(p)
    p.set_defaults(run=_route)

    p = commands.add_parser("serve", help="POST /v1/quality")
    p.add_argument("--weights", required=True)
    p.add_argument("--host", default="127.0.0.1")
    p.add_argument("--port", type=int, default=8200)
    p.add_argument("--no-cache", action="store_true")
    datasets(p)
    p.set_defaults(run=_serve)

    p = commands.add_parser("info", help="show a weights bundle")
    p.add_argument("--weights", required=True)
    p.set_defaults(run=_info)

    p = commands.add_parser(
        "collect", help="run a model over a dataset (model call)"
    )
    p.add_argument("--dataset", required=True)
    p.add_argument("--model", required=True)
    p.add_argument("--endpoint", help="override the registry endpoint URL")
    p.add_argument("--grader", choices=sorted(GRADERS))
    p.add_argument(
        "--gen",
        default="{}",
        help='generation options as JSON, e.g. {"max_tokens": 512}',
    )
    p.add_argument("--workers", type=int, default=1)
    p.add_argument("--limit", type=int)
    p.add_argument("--out", default=None)
    p.add_argument(
        "--merge",
        action="store_true",
        help="merge the rows into the dataset's executions.parquet, no prompt",
    )
    p.add_argument("--registry", default=None)
    datasets(p)
    p.set_defaults(run=_collect)

    p = commands.add_parser("grade", help="re-grade a model's executions")
    p.add_argument("--dataset", required=True)
    p.add_argument("--model", required=True)
    p.add_argument("--grader", required=True, choices=sorted(GRADERS))
    datasets(p)
    p.set_defaults(run=_grade)

    p = commands.add_parser(
        "measure-speed", help="measure a model's speed (model call)"
    )
    p.add_argument("--model", required=True)
    p.add_argument("--endpoint")
    p.add_argument("--prompts", type=int, default=8)
    p.add_argument("--prompt-file", help="text file with one prompt per line")
    p.add_argument("--max-tokens", type=int, default=256)
    p.add_argument("--gen", default="{}")
    p.add_argument(
        "--write",
        action="store_true",
        help="write the measured speed into the registry file (rewrites it)",
    )
    p.add_argument("--registry", default=None)
    p.set_defaults(run=_measure_speed)

    args = parser.parse_args(argv)
    try:
        args.run(args)
    except MFError as error:
        sys.exit(f"error: {error}")


def _import(args):
    queries, executions = import_legacy_pickle(args.src, args.name)
    if args.key_dir:
        queries, unmatched = attach_mmlu_gold(queries, args.key_dir)
        if unmatched:
            print(
                f"warning: {len(unmatched)} queries not found in the MMLU "
                f"key, gold left empty (e.g. {unmatched[:3]})"
            )
    io.save_dataset(args.datasets_dir, args.name, queries, executions)
    directory = io.dataset_dir(args.datasets_dir, args.name)
    io.write_split(
        directory / "splits" / f"{LEGACY_SPLIT}.json",
        split_ids(queries["sample_id"], {"train": 0.7, "val": 0.3}),
    )
    if not (directory / "splits" / "default.json").exists():
        io.write_split(
            directory / "splits" / "default.json",
            split_ids(queries["sample_id"]),
        )
    if args.cache_from:
        CachedEmbedder(
            name=EMBEDDING_MODEL, cache_path=cache_path(args)
        ).import_legacy(args.cache_from)
    _update_manifest(
        args.datasets_dir, args.name, args.src, queries, executions
    )
    gold = (
        f", {int(queries['gold'].notna().sum())} with gold"
        if "gold" in queries.columns
        else ""
    )
    print(
        f"{args.name}: {len(queries)} queries, {len(executions)} executions, "
        f"{executions['model_name'].nunique()} models{gold} -> {directory}"
    )


def _update_manifest(datasets_dir, name, src, queries, executions):
    """Record a dataset's counts; ``src=None`` keeps the recorded source."""
    path = Path(datasets_dir) / "manifest.json"
    manifest = (
        json.loads(path.read_text(encoding="utf-8")) if path.exists() else {}
    )
    previous = manifest.get(name) or {}
    manifest[name] = {
        "source": str(src) if src is not None else previous.get("source"),
        "n_queries": int(len(queries)),
        "n_executions": int(len(executions)),
        "models": sorted(executions["model_name"].unique().tolist()),
    }
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(manifest, indent=2), encoding="utf-8")


def _split(args):
    queries, _ = io.load_dataset(args.datasets_dir, args.dataset)
    fractions = dict(zip(("train", "val", "test"), args.fractions))
    parts = split_ids(queries["sample_id"], fractions, seed=args.seed)
    path = (
        io.dataset_dir(args.datasets_dir, args.dataset)
        / "splits"
        / f"{args.name}.json"
    )
    io.write_split(path, parts)
    print({part: len(ids) for part, ids in parts.items()})


def _train(args):
    config = apply_overrides(
        TrainConfig.load(args.config), _parse_overrides(args.override)
    )
    out_dir = train(config)
    meta = read_meta(out_dir)
    print(f"saved {out_dir}")
    print(
        f"final loss {meta['final_loss']:.6f} | {meta['n_train']} training "
        f"queries | {len(meta['models'])} models"
    )


def apply_overrides(config, overrides):
    """Return ``config`` with ``overrides`` applied; a ``score`` mapping is
    merged into the configured scoring policy."""
    if not overrides:
        return config
    overrides = dict(overrides)
    data = {k: getattr(config, k) for k in TrainConfig.__dataclass_fields__}
    data["score"] = {**config.score.__dict__, **overrides.pop("score", {})}
    data.update(overrides)
    return TrainConfig.from_dict(data)


def _parse_overrides(items):
    result = {}
    for item in items:
        key, _, value = item.partition("=")
        try:
            result[key] = json.loads(value)
        except json.JSONDecodeError:
            result[key] = value
    return result


def _split_part(args, meta):
    split_file = (
        io.dataset_dir(args.datasets_dir, meta["dataset"])
        / "splits"
        / f"{meta['split']}.json"
    )
    parts = io.read_split(split_file)
    part = args.part or ("val" if "val" in parts else "test")
    return part, parts[part]


def _evaluate(args):
    predictor = load_predictor(args)
    meta = predictor.meta
    registry = ModelRegistry.load(registry_path(args))
    queries, executions = io.load_dataset(args.datasets_dir, meta["dataset"])
    part, sample_ids = _split_part(args, meta)
    policies = [ScoreConfig(policy=scoring.QUALITY)]
    if meta.get("score"):
        policies.append(ScoreConfig.from_dict(meta["score"]))
    results = evaluate_policies(
        predictor, registry, queries, executions, sample_ids, policies
    )
    baseline_rows = baselines(
        queries, executions, predictor.models, sample_ids
    )
    out = Path(args.out or PACKAGE_ROOT / "results" / meta["name"])
    paths = write_tables(results, baseline_rows, out)
    if args.wtp_sweep:
        sweep = evaluate_wtp_sweep(
            predictor, registry, queries, executions, sample_ids
        )
        paths += write_tables(sweep, baseline_rows, out, prefix="wtp")
    if args.quality_sweep:
        sweep = evaluate_quality_sweep(
            predictor, registry, queries, executions, sample_ids
        )
        paths += write_tables(sweep, baseline_rows, out, prefix="quality")
    frame = pd.DataFrame([result.row() for result in results])
    print(
        f"weights {meta['name']} | dataset {meta['dataset']} | "
        f"{part} = {len(sample_ids)} queries"
    )
    print(frame[["policy", "accuracy", "cost", "mix"]].to_string(index=False))
    best_single = max(
        (row for row in baseline_rows if row["model"] != "oracle"),
        key=lambda row: row["accuracy"],
    )
    best = best_single
    print(
        f"best single model {best['model']}: accuracy "
        f"{best['accuracy']:.4f}, cost {best['cost']:.4f}"
    )
    print("written: " + ", ".join(str(path) for path in paths))


def _route(args):
    predictor = load_predictor(args)
    prompts = _read_prompts(args.input)
    scores = predictor.predict_quality(prompts)
    if args.policy == "config":
        params = dict(
            predictor.meta.get("score") or {"policy": scoring.QUALITY}
        )
    else:
        params = {
            "policy": args.policy,
            "willingness_to_pay": args.willingness_to_pay,
            "w_quality": args.w_quality,
            "w_latency": args.w_latency,
            "w_cost": args.w_cost,
            "min_quality": args.min_quality,
        }
    policy = params.pop("policy")
    pool = None
    if policy in (scoring.WTP, scoring.MULTI_OBJECTIVE):
        pool = pool_scores(predictor, ModelRegistry.load(registry_path(args)))
    decisions = scoring.route(
        policy, scores.matrix, scores.models, pool, **params
    )
    frame = scores.to_df()
    frame.insert(0, "prompt", prompts)
    frame.insert(1, "model", decisions)
    source = Path(args.input)
    out = Path(args.out or source.with_name(source.stem + "_decisions.csv"))
    out.parent.mkdir(parents=True, exist_ok=True)
    frame.to_csv(out, index=False)
    print(f"{len(prompts)} prompts -> {out} (policy {policy})")
    print(frame["model"].value_counts().to_string())


def _read_prompts(path):
    path = Path(path)
    if path.suffix == ".json":
        data = json.loads(path.read_text(encoding="utf-8"))
        return [
            item if isinstance(item, str) else item["prompt"] for item in data
        ]
    if path.suffix == ".csv":
        return pd.read_csv(path)["prompt"].astype(str).tolist()
    lines = path.read_text(encoding="utf-8").splitlines()
    return [line for line in lines if line.strip()]


def _serve(args):
    from .serving import serve

    predictor = (
        load_predictor(args)
        if not args.no_cache
        else load_predictor_nocache(args)
    )
    serve(predictor, args.host, args.port)


def load_predictor_nocache(args):
    from .api import load

    return load(args.weights)


def _info(args):
    meta = read_meta(args.weights)
    meta.pop("observed_per_model", None)
    print(json.dumps(meta, indent=2))


def _spec_with_endpoint(args):
    spec = ModelRegistry.load(registry_path(args)).get(args.model)
    if args.endpoint:
        spec = type(spec)(**{**spec.__dict__, "endpoint_url": args.endpoint})
    return spec


def _collect(args):
    queries, _ = io.load_dataset(args.datasets_dir, args.dataset)
    spec = _spec_with_endpoint(args)
    client = OpenAICompatibleClient.from_spec(spec)
    grader = make_grader(args.grader) if args.grader else None
    if args.limit:
        queries = queries.head(args.limit)
    out = Path(
        args.out
        or io.dataset_dir(args.datasets_dir, args.dataset)
        / f"executions_{args.model.replace('/', '_')}.parquet"
    )
    table = collect(
        queries,
        spec,
        client,
        grader=grader,
        gen_config=json.loads(args.gen),
        out_path=out,
        workers=args.workers,
    )
    failed = int((table["error"] != "").sum())
    print(f"{len(table)} executions -> {out} | {failed} failed")
    merge = args.merge or (
        sys.stdin.isatty()
        and input("merge into the dataset's executions.parquet? [y/N] ")
        .strip()
        .lower()
        == "y"
    )
    if merge:
        n = merge_executions(args.datasets_dir, args.dataset, table)
        target = io.dataset_dir(args.datasets_dir, args.dataset)
        print(f"merged into {target} ({n} rows)")


def merge_executions(datasets_dir, dataset, table):
    """Upsert ``table`` into the dataset's executions (rows of the same model
    and sample_id are replaced); returns the table size afterwards."""
    queries, existing = io.load_dataset(datasets_dir, dataset)
    model = table["model_name"].iloc[0]
    keep = ~(
        (existing["model_name"] == model)
        & existing["sample_id"].isin(table["sample_id"])
    )
    merged = pd.concat([existing[keep], table], ignore_index=True)
    io.save_dataset(
        datasets_dir,
        dataset,
        queries,
        merged,
    )
    _update_manifest(datasets_dir, dataset, None, queries, merged)
    return len(merged)


def _grade(args):
    queries, executions = io.load_dataset(args.datasets_dir, args.dataset)
    mask = executions["model_name"] == args.model
    graded = grade_executions(
        queries, executions[mask], make_grader(args.grader)
    )
    executions.loc[mask, "correct"] = graded["correct"].to_numpy()
    io.save_dataset(args.datasets_dir, args.dataset, queries, executions)
    accuracy = executions.loc[mask, "correct"].mean()
    print(
        f"re-graded {int(mask.sum())} rows of {args.model}: "
        f"accuracy {accuracy:.4f}"
    )


def _measure_speed(args):
    spec = _spec_with_endpoint(args)
    client = OpenAICompatibleClient.from_spec(spec)
    if args.prompt_file:
        prompts = _read_prompts(args.prompt_file)
    else:
        prompts = [
            "Explain matrix factorization in one paragraph."
        ] * args.prompts
    result = measure_speed(
        client, prompts, json.loads(args.gen), args.max_tokens
    )
    prefill, decode = (
        _tps(value) for value in (result["prefill_tps"], result["decode_tps"])
    )
    print(
        f"{args.model}: prefill {prefill} tok/s, decode {decode} tok/s "
        f"(n={result['n']})"
    )
    path = registry_path(args)
    if args.write:
        _update_speed(path, args.model, result)
        print(f"updated {path}")
    else:
        print(
            "registry entry to paste (or rerun with --write):\n"
            f"  speed:\n    prefill_tps: {prefill}\n"
            f"    decode_tps: {decode}\n    source: measured"
        )


def _tps(value):
    return "n/a" if value != value else f"{value:.1f}"


def _update_speed(path, model, result):
    with path.open(encoding="utf-8") as handle:
        data = yaml.safe_load(handle)
    for entry in data["models"]:
        if entry["name"] == model:
            entry["speed"] = {
                "prefill_tps": round(result["prefill_tps"], 2),
                "decode_tps": round(result["decode_tps"], 2),
                "source": "measured",
            }
    path.write_text(yaml.safe_dump(data, sort_keys=False), encoding="utf-8")


if __name__ == "__main__":
    main()
