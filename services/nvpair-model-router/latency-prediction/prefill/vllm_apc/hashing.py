# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import hashlib
import pickle
from typing import Any, Hashable, Sequence

BlockHash = bytes


def sha256(input: Any) -> bytes:
    """Hash a picklable object the way vLLM's default block-hash
    function does, so the same tokens give the same block hashes."""
    return hashlib.sha256(
        pickle.dumps(input, protocol=pickle.HIGHEST_PROTOCOL)
    ).digest()


NONE_HASH: BlockHash = sha256("vllm-none-hash")


def make_extra_keys(
    tenant_id: str | None = None,
    model_id: str | None = None,
    lora_id: str | None = None,
    modality_hash: bytes | None = None,
) -> tuple | None:
    """vLLM's tagged keys first, then our tenant and model tags; None
    when nothing is set, as vLLM passes None for a plain request."""
    keys = []
    if lora_id is not None:
        keys.append(("lora", lora_id))
    if modality_hash is not None:
        keys.append(("prompt_embeds", modality_hash))
    if tenant_id is not None:
        keys.append(("tenant", tenant_id))
    if model_id is not None:
        keys.append(("model", model_id))
    return tuple(keys) or None


def with_cache_salt(
    extra_keys: tuple[Hashable, ...] | None, cache_salt: str | None
) -> tuple[Hashable, ...] | None:
    """The extra keys of a request's first block under vLLM's
    ``generate_block_hash_extra_keys``: ``lora + mm + cache_salt +
    prompt_embeds``; later blocks carry `extra_keys` unchanged."""
    keys = tuple(extra_keys) if extra_keys else ()
    if not cache_salt:
        return keys or None
    salt = ("cache_salt", cache_salt)
    embeds = next(
        (
            index
            for index, key in enumerate(keys)
            if isinstance(key, tuple) and key[:1] == ("prompt_embeds",)
        ),
        len(keys),
    )
    return (*keys[:embeds], salt, *keys[embeds:])


def hash_block(
    parent_hash: BlockHash | None,
    token_ids: Sequence[int],
    extra_keys: tuple[Hashable, ...] | None = None,
) -> BlockHash:
    payload = (
        parent_hash or NONE_HASH,
        tuple(token_ids),
        tuple(extra_keys) if extra_keys else None,
    )
    return sha256(payload)


def hash_block_chain(
    token_ids: Sequence[int],
    block_size: int,
    extra_keys: tuple[Hashable, ...] | None = None,
    cache_salt: str | None = None,
) -> list[BlockHash]:
    """Hash every full block, chaining each hash on its parent hash.

    vLLM salts the first block only; the salt reaches every later block
    through its parent hash.
    """
    parent_hash = None
    block_hashes = []

    for start in range(0, len(token_ids) - block_size + 1, block_size):
        end = start + block_size
        keys = extra_keys
        if start == 0:
            keys = with_cache_salt(extra_keys, cache_salt)
        parent_hash = hash_block(parent_hash, token_ids[start:end], keys)
        block_hashes.append(parent_hash)

    return block_hashes


def extend_block_chain(
    block_hashes: list[BlockHash],
    token_ids: Sequence[int],
    block_size: int,
    extra_keys: tuple[Hashable, ...] | None = None,
    cache_salt: str | None = None,
) -> list[BlockHash]:
    """Extend a chain built over the leading tokens of `token_ids` in place.

    `block_hashes` must be the chain of the first `len(block_hashes) *
    block_size` tokens; the hashes of every further full block are appended.
    """
    parent_hash = block_hashes[-1] if block_hashes else None
    start = len(block_hashes) * block_size
    while start + block_size <= len(token_ids):
        end = start + block_size
        keys = extra_keys
        if start == 0:
            keys = with_cache_salt(extra_keys, cache_salt)
        parent_hash = hash_block(parent_hash, token_ids[start:end], keys)
        block_hashes.append(parent_hash)
        start = end
    return block_hashes
