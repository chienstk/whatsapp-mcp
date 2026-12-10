<#
Gerencia as instancias da ponte do WhatsApp (uma por numero) no NUC.

Configuracao: C:\central-mensagens\numeros.json (fora do Git), por exemplo:
{
  "instancias": [
    { "nome": "principal", "numero": "+5511999999999", "porta": 8081 }
  ]
}

Uso (PowerShell, na pasta do repositorio):
  .\scripts\instancia.ps1 status                  # todas as instancias
  .\scripts\instancia.ps1 compilar                # compila e copia a ponte para C:\central-mensagens\bin
  .\scripts\instancia.ps1 conectar  -Nome principal  # abre janela com o QR (servico precisa estar parado)
  .\scripts\instancia.ps1 instalar  -Nome principal  # cria o servico do Windows (ADMIN)
  .\scripts\instancia.ps1 iniciar   -Nome principal  # (ADMIN)
  .\scripts\instancia.ps1 parar     -Nome principal  # (ADMIN)
  .\scripts\instancia.ps1 remover   -Nome principal  # apaga so o servico, os dados ficam (ADMIN)
#>
param(
    [Parameter(Mandatory = $true, Position = 0)]
    [ValidateSet('status', 'compilar', 'conectar', 'instalar', 'iniciar', 'parar', 'remover')]
    [string]$Acao,
    [string]$Nome
)

$ErrorActionPreference = 'Stop'
$Base = 'C:\central-mensagens'
$Exe = Join-Path $Base 'bin\whatsapp-bridge.exe'
$ConfigPath = Join-Path $Base 'numeros.json'
$Repo = Split-Path $PSScriptRoot -Parent

function Get-Instancias {
    if (-not (Test-Path $ConfigPath)) { throw "Arquivo de configuracao nao encontrado: $ConfigPath" }
    $cfg = Get-Content $ConfigPath -Raw | ConvertFrom-Json
    $portas = @{}
    foreach ($i in $cfg.instancias) {
        if ($i.nome -notmatch '^[a-z0-9-]+$') { throw "Nome invalido '$($i.nome)': use letras minusculas, numeros e hifen." }
        if ($portas.ContainsKey([string]$i.porta)) { throw "Porta $($i.porta) repetida em '$($i.nome)' e '$($portas[[string]$i.porta])'." }
        $portas[[string]$i.porta] = $i.nome
    }
    return $cfg.instancias
}

function Get-Instancia([string]$n) {
    if (-not $n) { throw 'Informe -Nome <instancia>.' }
    $i = Get-Instancias | Where-Object { $_.nome -eq $n }
    if (-not $i) { throw "Instancia '$n' nao existe em $ConfigPath" }
    return $i
}

function Get-StoreDir($i) { Join-Path $Base "instancias\$($i.nome)\store" }
function Get-ServiceName($i) { "whatsapp-$($i.nome)" }

function Test-Admin {
    $p = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
    if (-not $p.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
        throw 'Esta acao precisa do PowerShell aberto como Administrador.'
    }
}

switch ($Acao) {
    'compilar' {
        $env:CC = 'C:\mingw64\bin\gcc.exe'; $env:CGO_ENABLED = '1'
        Push-Location (Join-Path $Repo 'whatsapp-bridge')
        try {
            go build -o whatsapp-bridge.exe .
            if ($LASTEXITCODE -ne 0) { throw 'Falha na compilacao.' }
            New-Item -ItemType Directory -Force (Split-Path $Exe) | Out-Null
            Copy-Item whatsapp-bridge.exe $Exe -Force
            Write-Host "Ponte copiada para $Exe (pare os servicos antes, se estiverem rodando)."
        } finally { Pop-Location }
    }

    'conectar' {
        $i = Get-Instancia $Nome
        $svc = Get-Service (Get-ServiceName $i) -ErrorAction SilentlyContinue
        if ($svc -and $svc.Status -ne 'Stopped') { throw "Pare o servico $($svc.Name) antes de conectar pelo QR." }
        $store = Get-StoreDir $i
        New-Item -ItemType Directory -Force $store | Out-Null
        $titulo = "WhatsApp $($i.nome) $($i.numero) - QR"
        $cmd = "`$host.UI.RawUI.WindowTitle='$titulo'; & '$Exe' -port $($i.porta) -store '$store'"
        Start-Process powershell.exe -ArgumentList '-NoExit', '-Command', $cmd -WindowStyle Maximized
        Write-Host "Janela '$titulo' aberta. Escaneie o QR; depois feche a janela (Ctrl+C) e instale o servico."
    }

    'instalar' {
        Test-Admin
        $i = Get-Instancia $Nome
        $name = Get-ServiceName $i
        $store = Get-StoreDir $i
        if (-not (Test-Path (Join-Path $store 'whatsapp.db'))) { throw "Instancia sem login. Rode 'conectar' primeiro." }
        $bin = "`"$Exe`" -port $($i.porta) -store `"$store`""
        sc.exe create $name binPath= $bin start= delayed-auto DisplayName= "WhatsApp $($i.nome) ($($i.numero))" | Out-Host
        sc.exe description $name "Ponte WhatsApp da Central de Mensagens - porta $($i.porta)" | Out-Null
        # Reinicia sempre que cair: 10 s, 10 s, depois 30 s; zera a contagem a cada dia
        sc.exe failure $name reset= 86400 actions= restart/10000/restart/10000/restart/30000 | Out-Host
        sc.exe failureflag $name 1 | Out-Host
        Start-Service $name
        Get-Service $name | Format-Table Name, Status, StartType -AutoSize
    }

    'iniciar' { Test-Admin; Start-Service (Get-ServiceName (Get-Instancia $Nome)); Get-Service (Get-ServiceName (Get-Instancia $Nome)) }
    'parar' { Test-Admin; Stop-Service (Get-ServiceName (Get-Instancia $Nome)); Get-Service (Get-ServiceName (Get-Instancia $Nome)) }

    'remover' {
        Test-Admin
        $name = Get-ServiceName (Get-Instancia $Nome)
        Stop-Service $name -ErrorAction SilentlyContinue
        sc.exe delete $name | Out-Host
        Write-Host 'Servico removido. Os dados da instancia foram mantidos.'
    }

    'status' {
        foreach ($i in Get-Instancias) {
            $svc = Get-Service (Get-ServiceName $i) -ErrorAction SilentlyContinue
            $escuta = [bool](Get-NetTCPConnection -LocalAddress 127.0.0.1 -LocalPort $i.porta -State Listen -ErrorAction SilentlyContinue)
            $store = Get-StoreDir $i
            $login = Test-Path (Join-Path $store 'whatsapp.db')
            $log = Join-Path $store 'bridge.log'
            $ultima = if (Test-Path $log) { (Get-Item $log).LastWriteTime.ToString('dd/MM HH:mm:ss') } else { '-' }
            [pscustomobject]@{
                Instancia = $i.nome
                Numero    = $i.numero
                Porta     = $i.porta
                Servico   = if ($svc) { [string]$svc.Status } else { 'nao instalado' }
                API       = if ($escuta) { 'ok' } else { 'fora' }
                Dados     = if ($login) { 'sim' } else { 'nao' }
                UltimoLog = $ultima
            }
        }
    }
}
