"""Evaluate routing policies on the true outcomes of a dataset split."""

from collections import Counter
from dataclasses import dataclass, field
from pathlib import Path

import numpy as np

from .config import ScoreConfig
from .core import scoring
from .data import io
from .errors import ConfigError, WeightsMismatchError

NO_MODEL = "no_model_correct"


@dataclass
class PolicyResult:
    policy: str
    params: dict
    accuracy: float
    cost: float
    mix: dict = field(default_factory=dict)
    unexecuted: int = 0
    decisions: list = field(default_factory=list)

    def row(self):
        return {
            "policy": self.policy,
            **self.params,
            "accuracy": self.accuracy,
            "cost": self.cost,
            "mix": "; ".join(
                f"{model}:{count}" for model, count in sorted(self.mix.items())
            ),
            "unexecuted": self.unexecuted,
        }


def pool_scores(predictor, registry):
    """Static cost / latency scores for the predictor's model pool."""
    models = predictor.models
    try:
        speeds = registry.speeds(models)
    except ConfigError as error:
        raise WeightsMismatchError(str(error)) from error
    averages = predictor.meta["avg_completion_tokens"]
    return scoring.PoolScores(
        {
            model: registry.get(model).decision_cost(averages[model])
            for model in models
        },
        scoring.latency_scores(speeds),
    )


def evaluate_policies(
    predictor, registry, queries, executions, sample_ids, policies
):
    """Run every policy on the selected queries; the quality prediction is
    computed once."""
    rows = io.select_rows(queries, sample_ids)
    models = predictor.models
    quality = predictor.predict_quality(rows["prompt"].tolist()).matrix
    performance = io.performance_matrix(rows, executions, models)
    costs = io.cost_matrix(rows, executions, models)
    pool = pool_scores(predictor, registry)
    results = []
    for policy in policies:
        decisions = scoring.route(
            policy.policy, quality, models, pool, **policy.params
        )
        results.append(
            _result(
                policy.policy,
                policy.params,
                decisions,
                performance,
                costs,
                models,
            )
        )
    return results


def evaluate_wtp_sweep(
    predictor, registry, queries, executions, sample_ids, grid=scoring.WTP_GRID
):
    rows = io.select_rows(queries, sample_ids)
    models = predictor.models
    quality = predictor.predict_quality(rows["prompt"].tolist()).matrix
    performance = io.performance_matrix(rows, executions, models)
    costs = io.cost_matrix(rows, executions, models)
    pool = pool_scores(predictor, registry)
    results = []
    for wtp in grid:
        decisions = scoring.route(
            scoring.WTP, quality, models, pool, willingness_to_pay=wtp
        )
        results.append(
            _result(
                scoring.WTP,
                {"willingness_to_pay": wtp},
                decisions,
                performance,
                costs,
                models,
            )
        )
    return results


def evaluate_quality_sweep(
    predictor,
    registry,
    queries,
    executions,
    sample_ids,
    weights=(0.0, 0.2, 0.4, 0.6, 0.8, 1.0),
    w_latency=0.2,
    w_cost=0.2,
):
    """Multi-objective routing while varying ``w_quality``."""
    policies = [
        ScoreConfig(
            policy=scoring.MULTI_OBJECTIVE,
            w_quality=w,
            w_latency=w_latency,
            w_cost=w_cost,
        )
        for w in weights
    ]
    return evaluate_policies(
        predictor, registry, queries, executions, sample_ids, policies
    )


def baselines(queries, executions, models, sample_ids):
    """Each single model and the cost-aware oracle on the selected queries."""
    rows = io.select_rows(queries, sample_ids)
    performance = io.performance_matrix(rows, executions, models)
    costs = io.cost_matrix(rows, executions, models)
    table = []
    for j, model in enumerate(models):
        table.append(
            {
                "model": model,
                "accuracy": float(np.nanmean(performance[:, j])),
                "cost": float(np.nansum(costs[:, j])),
            }
        )
    oracle = oracle_choices(performance, costs, models)
    table.append(
        {
            "model": "oracle",
            "accuracy": float(oracle["accuracy"]),
            "cost": float(oracle["cost"]),
        }
    )
    return table


def oracle_choices(performance, costs, models):
    """Cheapest model among the best correct ones, per query."""
    n = performance.shape[0]
    accuracy = np.zeros(n)
    cost = np.zeros(n)
    choices = []
    for i in range(n):
        row = performance[i]
        if np.all(np.isnan(row)):
            choices.append(NO_MODEL)
            continue
        best = np.nanmax(row)
        if best <= 0:
            choices.append(NO_MODEL)
            continue
        correct = np.flatnonzero(row == best)
        price = np.nan_to_num(costs[i], nan=0.0)
        j = correct[np.argmin(price[correct])]
        accuracy[i] = best
        cost[i] = price[j]
        choices.append(models[j])
    return {
        "accuracy": accuracy.mean(),
        "cost": cost.sum(),
        "decisions": choices,
    }


def _result(policy, params, decisions, performance, costs, models):
    index = np.array([models.index(name) for name in decisions])
    rows = np.arange(len(decisions))
    correct = performance[rows, index]
    unexecuted = int(np.isnan(correct).sum())
    price = np.nan_to_num(costs[rows, index], nan=0.0)
    return PolicyResult(
        policy=policy,
        params=params,
        accuracy=float(np.nan_to_num(correct, nan=0.0).mean()),
        cost=float(price.sum()),
        mix=dict(Counter(decisions)),
        unexecuted=unexecuted,
        decisions=list(decisions),
    )


def write_tables(results, baseline_rows, out_dir, prefix="evaluate"):
    """Write ``<prefix>_policies.csv`` and ``<prefix>_baselines.csv``."""
    out_dir = Path(out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    import pandas as pd

    policies_path = out_dir / f"{prefix}_policies.csv"
    pd.DataFrame([result.row() for result in results]).to_csv(
        policies_path, index=False
    )
    baselines_path = out_dir / f"{prefix}_baselines.csv"
    pd.DataFrame(baseline_rows).to_csv(baselines_path, index=False)
    return [policies_path, baselines_path]
