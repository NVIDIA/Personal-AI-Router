"""Read-only boundary between routing decisions and prefix metadata."""

from dataclasses import dataclass
from typing import Iterable, Protocol, Sequence


@dataclass(frozen=True)
class PrefixHit:
    estimated_tokens: int
    confirmed_tokens: int
    exact_repeat_at: float | None = None


class PrefixReader(Protocol):
    def lookup(
        self, instances: Iterable[str], tokens: Sequence[int], salt: str | None
    ) -> dict[str, PrefixHit]: ...
