#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -eu
# Keep platform checks and verified wheel transfers offline; the uv fixture
# supplies the package failure whose retry is under test.
case "${0##*/}" in
    nvidia-smi) printf 'CUDA UMD Version : 13.4\n' ;;
    df) printf 'Filesystem 1024-blocks Used Available Capacity Mounted\nfixture 100000000 0 100000000 0%% /\n' ;;
    uname) printf 'arm64\n' ;;
    sw_vers) printf '26.5\n' ;;
    curl)
        while [ "$#" -gt 0 ]; do
            if [ "$1" = -o ]; then
                shift
                printf 'wheel fixture\n' > "$1"
            fi
            shift
        done
        ;;
    shasum) cat > /dev/null ;;
    *) exit 2 ;;
esac
