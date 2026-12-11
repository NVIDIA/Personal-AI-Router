// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package latencyprediction

import (
	"errors"
	"math"
	"time"
)

// TotalLatency sums successful stage estimates for the same request and node.
// Pass the admission wait from EstimateWaiting and the full decode duration.
// Convert the Python Prefill estimate from seconds to a duration before calling.
func TotalLatency(admissionWait, loading, prefill, decode time.Duration) (time.Duration, error) {
	var total time.Duration
	for _, stage := range [...]time.Duration{admissionWait, loading, prefill, decode} {
		if stage < 0 {
			return 0, errors.New("stage duration must be non-negative")
		}
		if stage > math.MaxInt64-total {
			return 0, errors.New("total latency exceeds time.Duration range")
		}
		total += stage
	}
	return total, nil
}
