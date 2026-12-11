"""Matrix-factorization quality model.

A shared prompt encoder maps a prompt embedding to a latent vector of size
``rank``; every model owns a latent vector and a bias.  The predicted quality
of model ``j`` on prompt ``i`` is ``encoder(e_i) . v_j + b_j``.  Training is
full-batch Adam on the squared error over observed (prompt, model) entries.

The training loop is kept operation-for-operation identical to the original
RouterBench ``MFRouter`` so the same data, split and hyper-parameters
reproduce its parameters bit for bit.
"""

from dataclasses import dataclass

import numpy as np
import torch
import torch.nn as nn

LINEAR = "linear"
MLP = "mlp"
ENCODERS = (LINEAR, MLP)
MLP_HIDDEN = 256


@dataclass(frozen=True)
class MFConfig:
    rank: int = 64
    encoder: str = LINEAR
    lr: float = 0.001
    epochs: int = 200
    seed: int = 1234

    def validate(self):
        if self.encoder not in ENCODERS:
            raise ValueError(
                f"encoder must be one of {ENCODERS}, got {self.encoder!r}"
            )
        if self.rank <= 0:
            raise ValueError(f"rank must be positive, got {self.rank}")
        if self.epochs <= 0:
            raise ValueError(f"epochs must be positive, got {self.epochs}")


def _build_encoder(embedding_dim, config):
    if config.encoder == LINEAR:
        return nn.Linear(embedding_dim, config.rank)
    return nn.Sequential(
        nn.Linear(embedding_dim, MLP_HIDDEN),
        nn.ReLU(),
        nn.Linear(MLP_HIDDEN, config.rank),
    )


class MFModel:
    """Prompt encoder plus per-model factors; model names live in the meta."""

    def __init__(self, prompt_encoder, model_factors, model_bias):
        self.prompt_encoder = prompt_encoder
        self.model_factors = model_factors
        self.model_bias = model_bias

    @property
    def embedding_dim(self):
        first = (
            self.prompt_encoder[0]
            if isinstance(self.prompt_encoder, nn.Sequential)
            else self.prompt_encoder
        )
        return first.in_features

    @property
    def rank(self):
        return self.model_factors.shape[1]

    @classmethod
    def fit(cls, embeddings, performance, config):
        """Train on ``embeddings`` (n x d) and ``performance`` (n x m, NaN =
        not observed); returns ``(model, final_loss)``."""
        config.validate()
        torch.manual_seed(config.seed)
        X = torch.tensor(np.asarray(embeddings), dtype=torch.float32)
        # Column-major labels fix the loss reduction order; this is the layout
        # the legacy DataFrame[models].to_numpy() produced and the parameters
        # are bit-identical to it only in this layout.
        performance = np.asfortranarray(performance, dtype=np.float32)
        observed = torch.tensor(~np.isnan(performance))
        Y = torch.tensor(np.nan_to_num(performance, nan=0.0))
        prompt_encoder = _build_encoder(X.shape[1], config)
        model_factors = nn.Parameter(
            torch.randn(performance.shape[1], config.rank) * 0.01
        )
        model_bias = nn.Parameter(torch.zeros(performance.shape[1]))
        optimizer = torch.optim.Adam(
            list(prompt_encoder.parameters()) + [model_factors, model_bias],
            lr=config.lr,
        )
        for _ in range(config.epochs):
            predictions = prompt_encoder(X) @ model_factors.T + model_bias
            loss = ((predictions - Y) ** 2 * observed).sum() / observed.sum()
            optimizer.zero_grad()
            loss.backward()
            optimizer.step()
        prompt_encoder.eval()
        model = cls(
            prompt_encoder, model_factors.detach(), model_bias.detach()
        )
        return model, float(loss.item())

    def predict(self, embeddings):
        """Return the raw quality matrix (n x m, float32)."""
        X = torch.tensor(np.asarray(embeddings), dtype=torch.float32)
        if X.ndim == 1:
            X = X.unsqueeze(0)
        with torch.no_grad():
            latent = self.prompt_encoder(X)
            performance = latent @ self.model_factors.T + self.model_bias
        return performance.numpy()

    def state_dict(self):
        return {
            "prompt_encoder": self.prompt_encoder.state_dict(),
            "model_factors": self.model_factors.detach().clone(),
            "model_bias": self.model_bias.detach().clone(),
        }

    @classmethod
    def from_state_dict(cls, state, config):
        encoder_state = state["prompt_encoder"]
        key = "0.weight" if config.encoder == MLP else "weight"
        prompt_encoder = _build_encoder(encoder_state[key].shape[1], config)
        prompt_encoder.load_state_dict(encoder_state)
        prompt_encoder.eval()
        return cls(prompt_encoder, state["model_factors"], state["model_bias"])
