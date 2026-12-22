# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

# A previous manager may have exited before stopping its process-mode engines.
# Only match the exact bundled executable under an engine-specific PAIR marker.
$ErrorActionPreference = 'Stop'
$installBase = Join-Path $env:LOCALAPPDATA 'Nvidia Corporation\Personal AI Router\engine-bin'
$images = @{ollama = 'ollama.exe'; llamacpp = 'llama-server.exe'}
foreach ($engine in $images.Keys) {
    $dir = Join-Path $installBase $engine
    $binary = Join-Path $dir $images[$engine]
    $marker = Join-Path $dir 'installed-by-pair.json'
    if (!(Test-Path -LiteralPath $marker -PathType Leaf) -or !(Test-Path -LiteralPath $binary -PathType Leaf)) { continue }
    try {
        $paths = @($binary, $marker)
        for ($parent = [IO.DirectoryInfo]$dir; $parent -and $parent.FullName -ne $env:LOCALAPPDATA; $parent = $parent.Parent) {
            $paths += $parent.FullName
        }
        if ($paths | Where-Object { (Get-Item -LiteralPath $_ -Force).Attributes -band [IO.FileAttributes]::ReparsePoint }) { continue }
        if ((Get-Item -LiteralPath $marker).Length -gt 4096) { continue }
        if ((Get-Content -LiteralPath $marker -Raw | ConvertFrom-Json).engine -cne $engine) { continue }
        foreach ($proc in (Get-Process -Name ([IO.Path]::GetFileNameWithoutExtension($binary)) -ErrorAction SilentlyContinue)) {
            try {
                # Keep the process handle across the path check and termination.
                $null = $proc.Handle
                if ($proc.Path -ieq $binary) {
                    $proc.Kill()
                    if (!$proc.WaitForExit(5000)) { Write-Warning "Timed out stopping the retained $engine engine." }
                }
            } catch [InvalidOperationException] {
                # It exited while the normal shutdown was completing.
            } finally {
                $proc.Dispose()
            }
        }
    } catch {
        Write-Warning "Could not verify or stop the retained $engine engine: $_"
    }
}
