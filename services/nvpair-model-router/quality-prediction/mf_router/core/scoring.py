"""Routing policies over predicted quality.

Every function takes a raw predicted-quality matrix ``quality`` (one row per
query, one column per model in ``models`` order) and returns one model name
per query.  The arithmetic runs in float32 in the same operation order as the
original RouterBench router so its decisions are reproduced exactly.

Policies:

- ``quality``: the model with the highest predicted quality.
- ``wtp``: willingness to pay, ``quality * wtp - decision_cost``.
- ``multi_objective``: ``w_q * Q + w_l * L + w_c * C`` with Q clipped to
  [0, 1], L a latency score and C a cost score; ``min_quality`` marks models
  below a quality floor infeasible.
- ``threshold`` (``feasible_models``): all models with ``Q >= min_quality``.
"""

import numpy as np

QUALITY = "quality"
WTP = "wtp"
MULTI_OBJECTIVE = "multi_objective"
THRESHOLD = "threshold"
POLICIES = (QUALITY, WTP, MULTI_OBJECTIVE, THRESHOLD)

WTP_GRID = (
    1e-10, 1e-9, 1e-8, 1e-7, 1e-6, 1e-5, 1e-4, 1e-3,
    0.005, 0.01, 0.1, 0.5, 1.0, 1.5, 2.0, 10.0,
    50.0, 100.0, 500.0, 1000.0, 2000.0, 3000.0, 4000.0, 5000.0,
    7500.0, 10000.0, 25000.0, 50000.0, 75000.0, 100000.0, 1000000.0,
    1000000000.0,
)  # fmt: skip


class PoolScores:
    """Static per-model scores used by the cost-aware policies."""

    def __init__(self, decision_cost, latency_score):
        self.decision_cost = dict(decision_cost)
        self.cost_score = cost_scores(self.decision_cost)
        self.latency_score = dict(latency_score)

    def subset(self, models):
        return PoolScores(
            {m: self.decision_cost[m] for m in models},
            {m: self.latency_score[m] for m in models},
        )


def cost_scores(decision_cost):
    """``1 - cost / max_cost``; all 1.0 when no model costs anything."""
    max_cost = max(decision_cost.values())
    if max_cost <= 0:
        return {model: 1.0 for model in decision_cost}
    return {
        model: 1.0 - cost / max_cost for model, cost in decision_cost.items()
    }


def latency_scores(speeds):
    """Latency score from prefill / decode speed ranks (higher is faster).

    ``speeds`` maps model -> ``(prefill_tps, decode_tps)``.
    """
    models = list(speeds)
    count = len(models)
    prefill_rank = _ranks({m: speeds[m][0] for m in models})
    decode_rank = _ranks({m: speeds[m][1] for m in models})
    return {
        model: 1.0 - (prefill_rank[model] + decode_rank[model]) / (2 * count)
        for model in models
    }


def _ranks(values):
    """Competitive ranks: 0 is the fastest, ties share a rank."""
    return {
        model: sum(1 for other in values if values[other] > values[model])
        for model in values
    }


def feasible_models(quality, models, min_quality):
    quality = np.asarray(quality)
    if quality.ndim != 2 or quality.shape[1] != len(models):
        raise ValueError("quality must have one column per model")
    return [
        [models[j] for j in np.flatnonzero(row >= min_quality)]
        for row in quality
    ]


def route(policy, quality, models, pool=None, **params):
    """Choose one model per query; ``pool`` is required by wtp and
    multi_objective."""
    quality = np.asarray(quality)
    if quality.ndim != 2 or quality.shape[1] != len(models):
        raise ValueError("quality must have one column per model")
    if policy == QUALITY:
        index = quality.argmax(axis=1)
    elif policy == WTP:
        index = _wtp_index(quality, models, pool, params)
    elif policy == MULTI_OBJECTIVE:
        index = _multi_objective_index(quality, models, pool, params)
    elif policy == THRESHOLD:
        raise ValueError(
            "threshold is a feasibility filter; use feasible_models()"
        )
    else:
        raise ValueError(f"unknown policy {policy!r}; expected {POLICIES}")
    return [models[j] for j in index]


def _wtp_index(quality, models, pool, params):
    wtp = params.get("willingness_to_pay", 0.0)
    if not wtp or wtp <= 0:
        return quality.argmax(axis=1)
    if pool is None:
        raise ValueError("wtp policy needs pool scores")
    scores = np.empty(quality.shape, dtype=np.float32)
    for j, model in enumerate(models):
        scores[:, j] = quality[:, j] * wtp - pool.decision_cost[model]
    return scores.argmax(axis=1)


def _multi_objective_index(quality, models, pool, params):
    if pool is None:
        raise ValueError("multi_objective policy needs pool scores")
    w_quality = params.get("w_quality", 0.6)
    w_latency = params.get("w_latency", 0.2)
    w_cost = params.get("w_cost", 0.2)
    min_quality = params.get("min_quality")
    clipped = np.clip(quality, 0.0, 1.0)
    scores = np.empty(quality.shape, dtype=np.float32)
    for j, model in enumerate(models):
        column = w_quality * clipped[:, j]
        column = column + w_latency * pool.latency_score[model]
        column = column + w_cost * pool.cost_score[model]
        scores[:, j] = column
    if min_quality is not None:
        scores[clipped < min_quality] = -np.inf
    return scores.argmax(axis=1)
