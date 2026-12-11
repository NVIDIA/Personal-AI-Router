"""Query-disjoint splits.

A split assigns whole queries (by ``sample_id``) to train / val / test so the
same prompt never appears in two parts.  ``legacy_train_test`` reproduces the
original RouterBench split exactly (seed 42 shuffle, 70/30).
"""

import numpy as np

SEED = 42
LEGACY_FRACTIONS = {"train": 0.7, "val": 0.3}
DEFAULT_FRACTIONS = {"train": 0.7, "val": 0.15, "test": 0.15}


def shuffled_ids(sample_ids, seed=SEED):
    ids = [str(sample_id) for sample_id in sample_ids]
    np.random.seed(seed)
    np.random.shuffle(ids)
    return ids


def split_ids(sample_ids, fractions=None, seed=SEED):
    """Split unique ids into named parts by cumulative fractions."""
    fractions = dict(fractions or DEFAULT_FRACTIONS)
    total = sum(fractions.values())
    ids = list(dict.fromkeys(str(sample_id) for sample_id in sample_ids))
    ids = shuffled_ids(ids, seed)
    result = {}
    lower = 0
    cumulative = 0.0
    names = list(fractions)
    for index, name in enumerate(names):
        cumulative += fractions[name]
        upper = (
            len(ids)
            if index == len(names) - 1
            else int(len(ids) * cumulative / total)
        )
        result[name] = ids[lower:upper]
        lower = upper
    return result


def legacy_train_test(sample_ids, fraction=0.7, seed=SEED):
    """The original 70/30 split: returns ``(train_ids, val_ids)``."""
    ids = shuffled_ids(sample_ids, seed)
    cut = int(len(ids) * fraction)
    return ids[:cut], ids[cut:]
