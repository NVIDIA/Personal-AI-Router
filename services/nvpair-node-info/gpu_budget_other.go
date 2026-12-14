// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package main

// gpuPoolBudgetBytes returns 0 on platforms that do not enforce a Metal
// working-set budget. Zero means "budget unknown"; no detector on those
// platforms assigns a unified memory pool capacity from it.
func gpuPoolBudgetBytes() uint64 {
	return 0
}
