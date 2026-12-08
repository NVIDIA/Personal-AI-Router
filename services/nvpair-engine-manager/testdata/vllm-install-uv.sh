#!/bin/sh
# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
set -eu
install_dir=${UV_PYTHON_INSTALL_DIR%/python}
venv="$install_dir/venv"
case "$1" in
    venv)
        clear=false
        for argument in "$@"; do
            if [ "$argument" = --clear ]; then clear=true; fi
        done
        # uv refuses an existing environment unless replacement is requested.
        if [ -d "$venv" ]; then
            if [ "$clear" = false ]; then
                echo 'A virtual environment already exists' >&2
                exit 2
            fi
            rm -rf "$venv"
        fi
        mkdir -p "$venv/bin"
        printf 'home = test-python\n' > "$venv/pyvenv.cfg"
        ;;
    pip)
        metal=false
        for argument in "$@"; do
            case "$argument" in *vllm_metal-*) metal=true ;; esac
        done
        fail_package=true
        if [ "${NVPAIR_TEST_VLLM_FAILED_PACKAGE:-core}" = metal ] && [ "$metal" = false ]; then
            fail_package=false
        fi
        if [ "$fail_package" = true ] && [ ! -f "$install_dir/package-download-failed" ]; then
            : > "$install_dir/package-download-failed"
            echo 'simulated package download failure' >&2
            exit 1
        fi
        printf '#!/bin/sh\nexit 0\n' > "$venv/bin/vllm"
        chmod +x "$venv/bin/vllm"
        ;;
    *) exit 2 ;;
esac
