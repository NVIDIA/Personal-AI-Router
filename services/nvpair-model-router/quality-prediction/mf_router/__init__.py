"""Matrix-factorization quality predictor for LLM routing.

Other modules use only the names exported here:

    import mf_router
    predictor = mf_router.load("path/to/weights")
    scores = predictor.predict_quality(["query text"], candidates=[...])
    scores.models, scores.matrix, scores.to_df()
"""

from .api import QualityPredictor, QualityScores, load
from .errors import UnknownModelError, WeightsMismatchError

__version__ = "0.1.0"

__all__ = [
    "QualityPredictor",
    "QualityScores",
    "UnknownModelError",
    "WeightsMismatchError",
    "load",
    "__version__",
]
