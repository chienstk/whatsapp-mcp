<#
Instala (ou reinstala) o servico "central-mensagens", que sobe e vigia todas as pontes do WhatsApp.
Rode no PowerShell como Administrador:
  powershell -ExecutionPolicy Bypass -File "<repo>\scripts\instalar-gerenciador.ps1"
#>
$ErrorActionPreference = 'Stop'
$p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
    throw 'Abra o PowerShell como Administrador.'
}

$nome = 'central-mensagens'
$exe = 'C:\central-mensagens\bin\gerenciador.exe'
if (-not (Test-Path $exe)) { throw "Nao encontrei $exe" }

# Para qualquer gerenciador/ponte rodando fora do servico (testes)
Get-Process gerenciador, whatsapp-bridge -ErrorAction SilentlyContinue | Stop-Process -Force

if (Get-Service $nome -ErrorAction SilentlyContinue) {
    Stop-Service $nome -ErrorAction SilentlyContinue
    sc.exe delete $nome | Out-Null
    Start-Sleep 2
}

sc.exe create $nome binPath= "`"$exe`"" start= auto DisplayName= 'Central de Mensagens (WhatsApp)' | Out-Host
sc.exe description $nome 'Sobe e vigia as pontes do WhatsApp e sincroniza com o app Central de Conversas.' | Out-Null
# Se cair: reinicia em 5 s, 10 s, depois 30 s; zera a contagem a cada dia
sc.exe failure $nome reset= 86400 actions= restart/5000/restart/10000/restart/30000 | Out-Host
sc.exe failureflag $nome 1 | Out-Host
Start-Service $nome
Start-Sleep 3
Get-Service $nome | Format-Table Name, Status, StartType -AutoSize
Write-Host 'Log: C:\central-mensagens\logs\gerenciador.log'
