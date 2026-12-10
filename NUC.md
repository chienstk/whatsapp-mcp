# Central de Mensagens — servidor no NUC (Windows 11)

Este fork roda num NUC com Windows 11 Pro, 24/7, como ponte entre vários números de WhatsApp e o app
web **Central de Conversas** (Lovable + Supabase). A IA de atendimento roda no app; o NUC só recebe,
envia e sincroniza.

## Arquitetura

```
 WhatsApp ──► whatsapp-bridge.exe (1 por número, porta própria, só 127.0.0.1)
                 │  banco local: instancias\<nome>\store\messages.db
                 │  fila local app_fila ──► POST /api/public/ingest   (mensagens, reações)
                 │  GET /api/public/outbox ──► envia pelo WhatsApp ──► POST /api/public/outbox
                 ▲
 gerenciador.exe (serviço do Windows "central-mensagens")
   - sobe e vigia uma ponte por número (numeros.json), reinicia se cair
   - envia ao app o estado/QR de cada número (tipo "conexao") e o ping de 1 em 1 min
   - executa comandos do app (GET/POST /api/public/comandos): nova_instancia, conectar, desconectar
```

Conectar um número novo não exige tocar no NUC: no app, **Administração → Integração → WhatsApp →
Conectar novo número**, e o QR aparece lá.

## Pastas (fora do Git)

| Caminho | Conteúdo |
|---|---|
| `C:\central-mensagens\bin\` | `whatsapp-bridge.exe`, `gerenciador.exe` |
| `C:\central-mensagens\numeros.json` | instâncias: nome, número, porta (o gerenciador mantém) |
| `C:\central-mensagens\.env` | `APP_BASE_URL`, `APP_TOKEN` e opções (segredos: nunca no Git) |
| `C:\central-mensagens\instancias\<nome>\store\` | sessão do WhatsApp, banco local, mídias, `bridge.log` |
| `C:\central-mensagens\logs\gerenciador.log` | log do serviço |

Exemplo de `.env`:

```
APP_BASE_URL=https://<url-do-app>
APP_TOKEN=<token gerado em Administração → Integração>
APP_SAIDAS_CELULAR=1   # envia ao app as mensagens que o dono manda pelo celular (direcao "saida")
APP_REACOES=1          # envia reações (emoji) ao app
```

## Sincronização com o app

- **Entrada:** só mensagens novas de conversas individuais (sem grupos, status, canais). Telefone real do
  contato (LID convertido), nome, legenda, mídia em base64 (até 15 MB) e dados de anúncio
  click-to-WhatsApp (`ad_id`, `ctwa_clid`, `source_url`, `headline`, `anuncio`).
- **Histórico:** ao conectar, só 1 dia (`-history-days 1`); o histórico **não** vai para o app, para a IA
  não responder conversas antigas.
- **Saída:** a cada 3 s lê a outbox do app, envia (texto ou arquivo, 2 s entre envios) e dá baixa
  `enviada`/`falhou` com o `id_externo`. Envios ficam registrados no NUC para nunca repetir.
- **Garantia de entrega:** fila local com novas tentativas (até a cada 10 min, sem limite) e
  **reconciliação a cada 10 min** (o que está no banco local e o app não confirmou volta para a fila).
  O app deduplica por `id_externo`. Contadores em `GET http://127.0.0.1:<porta>/api/sync`.

## API local de cada ponte (só 127.0.0.1)

| Rota | Uso |
|---|---|
| `GET /api/conexao` | estado (`aguardando_qr`, `conectado`, `desconectado`, `erro`) e QR atual |
| `POST /api/conectar` | gera QR para conectar o número |
| `POST /api/desconectar` | desconecta o número do WhatsApp |
| `GET /api/sync` | fila pendente, enviadas 24 h, recusadas, falhas de saída |
| `POST /api/send`, `/api/download` | rotas originais do projeto |

## Scripts (`scripts\`, rodar como Administrador quando indicado)

| Script | O que faz |
|---|---|
| `instalar-gerenciador.ps1` (admin) | cria o serviço `central-mensagens` (automático, reinicia se cair) |
| `atualizar.ps1` (admin) | para o serviço, copia os `.exe` compilados para `bin\` e religa |
| `trocar-token.ps1` | troca o `APP_TOKEN` no `.env` sem mostrar o token na tela |
| `instancia.ps1` | utilitário antigo por instância (compilar/status); substituído pelo gerenciador |

## Compilar

Pré-requisitos: Go, Git, Python 3.12 + uv, e o gcc do WinLibs copiado para `C:\mingw64` (o linker do
MinGW não aceita espaço no caminho do usuário). O **Smart App Control** do Windows precisa estar
desligado, senão bloqueia os `.exe` compilados.

```powershell
# ponte (usa SQLite com cgo)
cd whatsapp-bridge
$env:CC = 'C:\mingw64\bin\gcc.exe'; $env:CGO_ENABLED = '1'
go build -o whatsapp-bridge.exe .

# gerenciador
cd ..\gerenciador
$env:CGO_ENABLED = '0'
go build -o gerenciador.exe .

# publicar (admin)
..\scripts\atualizar.ps1
```

Flags da ponte: `-port`, `-store`, `-history-days` (padrão 1), `-headless` (usado pelo gerenciador).

## Operação 24/7

- Serviço `central-mensagens` em início automático, com reinício em caso de falha.
- Horário sincronizado com `a.st1.ntp.br`/`b.st1.ntp.br`.
- Pendentes (etapa 8): BIOS “ligar ao voltar energia”, plano de energia sem suspensão, Windows Update
  sem reiniciar no expediente, teste de reinício completo.

## Próximas etapas

- Coletor de SMS (celulares Android com “SMS Gateway for Android”) + monitoramento de saúde.
- Banco unificado + servidor MCP único filtrável por número/origem.
- Backup diário de `instancias\*\store` e comando de status geral.
