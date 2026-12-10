<#
Troca o token do app no arquivo C:\central-mensagens\.env sem mostrar o token na tela.
Se o servico central-mensagens existir e o PowerShell for Administrador, reinicia o servico.
#>
$ErrorActionPreference = 'Stop'
$envPath = 'C:\central-mensagens\.env'
$seguro = Read-Host 'Cole o token novo e aperte Enter' -AsSecureString
$token = [Runtime.InteropServices.Marshal]::PtrToStringAuto([Runtime.InteropServices.Marshal]::SecureStringToBSTR($seguro)).Trim()
if ($token.Length -lt 20) { throw 'Token muito curto; nada foi alterado.' }

$linhas = if (Test-Path $envPath) { @(Get-Content $envPath | Where-Object { $_ -notmatch '^APP_TOKEN=' }) } else { @() }
$linhas += "APP_TOKEN=$token"
Set-Content -Path $envPath -Value $linhas -Encoding ascii
Write-Host "Token atualizado em $envPath"

if (Get-Service central-mensagens -ErrorAction SilentlyContinue) {
    try { Restart-Service central-mensagens; Write-Host 'Servico central-mensagens reiniciado.' }
    catch { Write-Host 'Reinicie o servico como Administrador: Restart-Service central-mensagens' }
}
