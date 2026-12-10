# Rodando no NUC (Windows)

Pré-requisitos: Go, Python 3.12, uv, Git e gcc do WinLibs copiado para `C:\mingw64` (o linker do MinGW não aceita espaço no caminho).

Compilar a ponte:

```powershell
cd whatsapp-bridge
$env:CC = 'C:\mingw64\bin\gcc.exe'; $env:CGO_ENABLED = '1'
go build -o whatsapp-bridge.exe .
.\whatsapp-bridge.exe   # primeira vez mostra o QR
```

A API REST da ponte escuta só em 127.0.0.1:8080 (nada exposto na rede).

Servidor MCP / teste rápido de leitura:

```powershell
cd whatsapp-mcp-server
$py = "$env:LOCALAPPDATA\Programs\Python\Python312\python.exe"
uv sync --python $py
uv run --python $py python -c "import whatsapp as w; print(len(w.list_chats(limit=5)))"
```