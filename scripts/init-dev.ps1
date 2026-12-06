$ErrorActionPreference = 'Stop'
$directory = Join-Path (Split-Path -Parent $PSScriptRoot) '.local-dev'
New-Item -ItemType Directory -Path $directory -Force | Out-Null
$logsDirectory = Join-Path (Split-Path -Parent $PSScriptRoot) 'logs'
New-Item -ItemType Directory -Path $logsDirectory -Force | Out-Null
if (-not $IsWindows -and $PSVersionTable.PSVersion.Major -ge 6) {
    chmod 700 $directory
}
foreach ($name in 'db-owner', 'db-app') {
    $path = Join-Path $directory $name
    if (-not (Test-Path -LiteralPath $path)) {
        $bytes = New-Object byte[] 32
        $generator = [Security.Cryptography.RandomNumberGenerator]::Create()
        try {
            $generator.GetBytes($bytes)
            $value = [BitConverter]::ToString($bytes).Replace('-', '').ToLowerInvariant()
            $file = [IO.File]::Open($path, [IO.FileMode]::CreateNew)
            try {
                $file.Write([Text.Encoding]::ASCII.GetBytes($value), 0, $value.Length)
            } finally {
                $file.Dispose()
            }
        } finally {
            $generator.Dispose()
        }
    }
    if (-not $IsWindows -and $PSVersionTable.PSVersion.Major -ge 6) {
        chmod 644 $path
    }
}
