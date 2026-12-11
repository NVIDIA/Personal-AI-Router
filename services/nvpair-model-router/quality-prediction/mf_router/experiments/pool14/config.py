"""Paths and constants of the pool-14 experiment."""

from pathlib import Path

from ...config import PACKAGE_ROOT

HERE = Path(__file__).resolve().parent
REPO_ROOT = PACKAGE_ROOT.parent
DATASETS = (
    "mmlu",
    "arc-challenge",
    "gsm8k",
    "hellaswag",
    "mbpp",
    "winogrande",
)
SPLIT = "legacy_70_30"
NEW_MODELS = ("gemma-4-26b-a4b", "qwen3.6-35b-a3b")
HISTORICAL_DIR = PACKAGE_ROOT / "datasets"
HISTORICAL_REGISTRY = PACKAGE_ROOT / "configs" / "models.yaml"
JOINT_REGISTRY = PACKAGE_ROOT / "configs" / "models_edge_joint.yaml"
MMLU_KEY_DIR = REPO_ROOT / "data" / "mmlu_key"
MC_KEY_DIR = REPO_ROOT / "data" / "mc_key"
GSM8K_KEY = REPO_ROOT / "data" / "gsm8k_key" / "train.parquet"
MBPP_KEY_DIR = REPO_ROOT / "data" / "mbpp_key_sanitized"
EMBEDDING_MODEL = "all-MiniLM-L6-v2"
EMBEDDING_CACHE = HISTORICAL_DIR / "cache" / "embeddings.pkl"
DATA_DIR = HERE / "data"
RESULTS_DIR = HERE / "results"
PILOT_PER_DATASET = 10
