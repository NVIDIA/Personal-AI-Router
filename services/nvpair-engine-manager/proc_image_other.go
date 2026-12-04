// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !windows

package main

// execImage has no source beyond /proc on these systems, so procImage's /proc
// read is the only answer and this returns "".
func execImage(int) string { return "" }
