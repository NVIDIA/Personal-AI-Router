"""Pool-14 experiment: historical 12-model pool versus a 14-model pool.

Run from the repository root::

    python -m mf_router.experiments.pool14 <command>

The plan is ``docs/六数据集补跑与路由评测方案.md``.  Inputs are the
historical tables in ``mf_router/datasets`` and the answer files in the
repository's ``data/`` directory; every output of the experiment stays in
this folder (``data/`` and ``results/``).
"""

__all__ = ["GRADER_VERSION"]

from .grading import GRADER_VERSION
