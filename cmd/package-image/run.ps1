$ErrorActionPreference = 'Stop'
$mintGoCommand = 'go.exe'

if ($env:GOROOT) {
    $mintSDKGo = [IO.Path]::Combine($env:GOROOT, 'bin', 'go.exe')
    if (Test-Path -LiteralPath $mintSDKGo -PathType Leaf) {
        $mintGoCommand = $mintSDKGo
    } else {
        Remove-Item Env:GOROOT
    }
}

& $mintGoCommand run ./cmd/package-image @args
exit $LASTEXITCODE
