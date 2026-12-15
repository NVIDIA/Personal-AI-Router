# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

$ErrorActionPreference = 'Stop'
$root = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid().ToString())
$env:LOCALAPPDATA = $root
$ping = Join-Path ([Environment]::SystemDirectory) 'ping.exe'
$base = Join-Path $root 'Nvidia Corporation\Personal AI Router\engine-bin'
$children = @()
function Start-TestEngine($dir, $name) {
    $null = New-Item -ItemType Directory -Force $dir
    $image = Join-Path $dir $name
    # A small native executable keeps the same image-path checks inexpensive on ARM64.
    Copy-Item -LiteralPath $ping -Destination $image
    $p = Start-Process -FilePath $image -ArgumentList '-n','180','127.0.0.1' -PassThru -WindowStyle Hidden
    if ($p.WaitForExit(250)) { throw "Fixture $image exited early." }
    return $p
}
try {
    $ollama = Start-TestEngine (Join-Path $base 'ollama') 'ollama.exe'
    $children += $ollama
    $llama = Start-TestEngine (Join-Path $base 'llamacpp') 'llama-server.exe'
    $children += $llama
    $external = Start-TestEngine (Join-Path $root 'vendor') 'ollama.exe'
    $children += $external
    Set-Content (Join-Path $base 'ollama\installed-by-pair.json') '{"engine":"ollama"}'
    Set-Content (Join-Path $base 'llamacpp\installed-by-pair.json') '{"engine":"other"}'
    $model = Join-Path $root 'model.gguf'
    Set-Content $model 'weights'

    & (Join-Path $PSScriptRoot 'stop-retained-engines.ps1')
    if (!$ollama.HasExited -or $llama.HasExited -or $external.HasExited) { throw 'Process cleanup did not respect ownership.' }

    Set-Content (Join-Path $base 'llamacpp\installed-by-pair.json') '{"engine":"llamacpp"}'
    & (Join-Path $PSScriptRoot 'stop-retained-engines.ps1')
    if (!$llama.HasExited -or $external.HasExited) { throw 'llama.cpp cleanup did not preserve the external engine.' }
    foreach ($file in 'ollama\ollama.exe','ollama\installed-by-pair.json','llamacpp\llama-server.exe','llamacpp\installed-by-pair.json') {
        if (!(Test-Path (Join-Path $base $file))) { throw "Missing retained file $file." }
    }
    if ((Get-Content $model) -ne 'weights') { throw 'Model changed during cleanup.' }
} finally {
    foreach ($child in $children) {
        if (!$child.HasExited) { $child.Kill(); $null = $child.WaitForExit(5000) }
        $child.Dispose()
    }
    Remove-Item -LiteralPath $root -Recurse -Force
}
