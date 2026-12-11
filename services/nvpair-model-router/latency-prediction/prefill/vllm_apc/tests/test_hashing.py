# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import unittest

from vllm_apc.hashing import hash_block, hash_block_chain, make_extra_keys


class HashBlockChainTest(unittest.TestCase):
    def test_only_full_blocks_are_hashed(self):
        self.assertEqual(len(hash_block_chain(range(35), 16)), 2)
        self.assertEqual(hash_block_chain(range(15), 16), [])

    def test_is_deterministic_and_content_sensitive(self):
        tokens = list(range(64))
        first = hash_block_chain(tokens, 16)
        self.assertEqual(first, hash_block_chain(list(tokens), 16))
        changed = list(tokens)
        changed[40] += 1
        hashes = hash_block_chain(changed, 16)
        self.assertEqual(hashes[:2], first[:2])
        self.assertNotEqual(hashes[2], first[2])
        self.assertNotEqual(hashes[3], first[3])

    def test_first_hash_has_no_parent(self):
        tokens = list(range(16))
        self.assertEqual(
            hash_block_chain(tokens, 16), [hash_block(None, tokens)]
        )

    def test_extra_keys_separate_tenants_models_and_loras(self):
        tokens = list(range(32))
        base = hash_block_chain(tokens, 16, make_extra_keys())
        for keys in (
            make_extra_keys(tenant_id="a"),
            make_extra_keys(model_id="other"),
            make_extra_keys(lora_id="lora"),
            make_extra_keys(modality_hash=b"img"),
        ):
            self.assertNotEqual(hash_block_chain(tokens, 16, keys), base)
        tenant = make_extra_keys(tenant_id="a")
        self.assertEqual(
            hash_block_chain(tokens, 16, tenant),
            hash_block_chain(tokens, 16, tenant),
        )

    def test_plain_requests_hash_like_vllm(self):
        # vLLM v0.34.0: sha256 over pickle protocol 5 of
        # (parent or NONE_HASH, tokens, extra_keys or None), chained per block.
        first = bytes.fromhex(
            "fe8fa5dda3210d0ca2031e37cbe3b001"
            "186773cd1c710beb2d45fcb51d434798"
        )
        second = bytes.fromhex(
            "8be7aaa33831156d316f1f463ae57e64"
            "3deb63f42e633e2d631df88815cc4629"
        )
        self.assertIsNone(make_extra_keys())
        self.assertEqual(hash_block_chain(range(16), 16), [first])
        self.assertEqual(hash_block_chain(range(32), 16)[1], second)

    def test_extra_keys_follow_vllm_tags(self):
        keys = make_extra_keys(
            lora_id="lora", modality_hash=b"img", tenant_id="t"
        )
        self.assertEqual(
            keys,
            (("lora", "lora"), ("prompt_embeds", b"img"), ("tenant", "t")),
        )


if __name__ == "__main__":
    unittest.main()
