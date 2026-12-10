<#
Atualiza os programas do servico central-mensagens com a versao compilada no repositorio.
Rode no PowerShell como Administrador:
  powershell -ExecutionPolicy Bypass -File "<repo>\scripts\atualizar.ps1"
#>
$ErrorActionPreference = 'Stop'
$p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) { throw 'Abra o PowerShell como Administrador.' }

$repo = Split-Path $PSScriptRoot -Parent
$bin = 'C:\central-mensagens\bin'
$novos = @(
    @{ de = Join-Path $repo 'whatsapp-bridge\whatsapp-bridge.exe'; para = Join-Path $bin 'whatsapp-bridge.exe' },
    @{ de = Join-Path $repo 'gerenciador\gerenciador.exe'; para = Join-Path $bin 'gerenciador.exe' }
)
foreach ($n in $novos) { if (-not (Test-Path $n.de)) { throw "Nao encontrei $($n.de)" } }

Stop-Service central-mensagens
Start-Sleep 2
Get-Process whatsapp-bridge -ErrorAction SilentlyContinue | Stop-Process -Force
foreach ($n in $novos) { Copy-Item $n.de $n.para -Force }
Start-Service central-mensagens
Start-Sleep 3
Get-Service central-mensagens | Format-Table Name, Status, StartType -AutoSize
Write-Host 'Atualizado.'
