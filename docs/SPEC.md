# Open Litchi — Especificação de Produto e Arquitetura (v0.1)

> **Visão em uma frase:** Uma plataforma open-source e *self-hosted* de ambientes autônomos por tarefa ("Devin Open Source") que orquestra agentes de código CLI dentro de VMs Linux reais distribuídas em homelabs, VPSs e VMs, acompanhadas de uma única torre de controle web.

---

## 1. Contexto e Posicionamento

### 1.1 O salto frente ao fluxo síncrono (Worktrees Locais → Open Litchi)

Ferramentas locais baseadas em *git worktrees* funcionam muito bem para desenvolvimento **síncrono**, onde o humano abre a tarefa, compartilha o ambiente da própria máquina e acompanha em tempo real. Porém, esse modelo esbarra em limites claros quando o objetivo passa a ser delegação **assíncrona e paralela**:

- Worktrees compartilham o mesmo sistema operacional, portas, bancos de dados, processos e credenciais.
- O agente não consegue subir stacks completas (Docker Compose, bancos isolados, serviços em background, browser) sem conflitar com outras tarefas ou com o host.
- Escalar para múltiplas máquinas (homelabs, VPSs, VMs) exige gambiarras de rede e supervisão manual.

O **Open Litchi** nasce para resolver isso elevando a unidade de execução de *worktree* para **Ambiente Completo Isolado (VM Linux via Incus)**, gerenciado por um **Control Plane central**.

### 1.2 Público-alvo e Escopo da V1

- **Alvo principal:** Uso *self-hosted* single-operator (um dev operando sua própria frota de homelabs, VPSs e VMs), publicado como projeto open source para outros devs hospedarem a própria instância.
- **Princípio de design:** Não reimplementar o loop interno de coding agents. O Open Litchi é o **sistema operacional, a infraestrutura de ambientes, o barramento de ferramentas (browser/MCP) e a torre de controle** para rodar os melhores CLIs do mercado (**Claude Code, Codex, OpenCode**, etc.) de forma autônoma.

### 1.3 Não-objetivos da V1 (Explicitamente fora de escopo)

- Multi-tenancy / SaaS para clientes não confiáveis (RBAC complexo, isolamento inter-tenant, billing).
- Construir um coding agent proprietário do zero.
- Desktop completo com *computer-use* genérico para apps GUI arbitrários (foco da V1 é browser + terminal + serviços).
- ChatOps bidirecional completo via bots de mensageria (na V1 os canais de chat atuam como **notificação push** com link para a Web UI).

---

## 2. Arquitetura Geral

O sistema é dividido em **4 componentes principais**, organizados em 3 camadas: **Control Plane**, **Node Fleet** e **VM Sandbox**.

```mermaid
flowchart TB
    User["Operador (Browser / Mobile)"]
    Triggers["Gatilhos (GitHub / Cron / Webhooks)"]
    Push["Notificações (Telegram / Discord / Slack)"]

    subgraph CP["Control Plane (litchi-server - Go)"]
        API["REST + WebSocket API + Embedded React UI"]
        Sched["Scheduler & Automation Engine"]
        Vault["Cofre Criptografado + LLM Proxy Opcional"]
        Proxy["Reverse Proxy (PTY / noVNC / HTTP Preview)"]
        DB[("SQLite / Postgres")]
    end

    subgraph N1["Node: Homelab (litchi-node - Go)"]
        ND1["Node Daemon + Incus Client"]
        subgraph VM1["VM Incus: Tarefa #42"]
            VA1["litchi-vm-agent (Go)"]
            MCP1["litchi-mcp + Playwright + Xvfb (TS)"]
            CLI1["Agent CLI (Claude / Codex / OpenCode)"]
            App1["App + Docker + DBs"]
        end
    end

    subgraph N2["Node: VPS Linux+KVM (litchi-node - Go)"]
        ND2["Node Daemon + Incus Client"]
        VM2["VM Incus: Tarefa #43"]
    end

    User --> API
    User --> Proxy
    Triggers --> Sched
    Sched --> Push
    API --> DB
    Sched --> DB
    Vault --> DB

    ND1 -- "Outbound WS/gRPC (Zero NAT)" --> Proxy
    ND2 -- "Outbound WS/gRPC (Zero NAT)" --> Proxy
    ND1 --> VA1
    VA1 --> CLI1
    CLI1 -- "MCP local" --> MCP1
    MCP1 --> App1
```

### 2.1 Stack Tecnológica

| Componente | Linguagem / Tech | Justificativa |
|---|---|---|
| **Control Plane (`litchi-server`)** | Go + SQLite (padrão) / Postgres (opcional) | Binário único estático, embed da Web UI, alta concorrência para multiplexar proxies WebSocket/gRPC/noVNC/HTTP. |
| **Node Daemon (`litchi-node`)** | Go + `github.com/lxc/incus/v6/client` | SDK oficial e nativo do Incus, binário único fácil de instalar em qualquer Linux homelab/VPS. |
| **VM Agent (`litchi-vm-agent`)** | Go | Binário leve dentro da VM para lifecycle, PTY, execução de hooks, CLI adapters e ponte com o Node. |
| **VM MCP & Browser (`litchi-mcp`)** | TypeScript (Node.js) + Playwright + `@modelcontextprotocol/sdk` | Ecossistema de primeira classe para automação de browser (CDP/Playwright) e servidor MCP. |
| **Web UI ("Torre de Controle")** | React + TypeScript + Vite + Tailwind + `xterm.js` + `noVNC` | Experiência fluida para timeline em tempo real, terminal interativo e visualização/takeover do browser. |

---

## 3. Camada de Ambientes e Virtualização (Incus)

### 3.1 Driver de Virtualização

- **Driver padrão da V1:** **Incus** rodando em hosts Linux com KVM (e suporte opcional a *system containers* Incus com nesting quando o host/projeto não exigir VM KVM completa).
- **Abstração:** O `litchi-node` encapsula todas as operações atrás de uma interface `SandboxDriver` (`CreateFromSnapshot`, `Start`, `Stop`, `Snapshot`, `Delete`, `Exec`, `AttachNetwork`, `Stats`), mantendo a porta aberta para drivers futuros (Proxmox VE, Firecracker, Docker) sem vazar detalhes do Incus para o Control Plane.

### 3.2 Imagem Base Open Litchi

Cada Node mantém uma imagem base padronizada do Open Litchi contendo:

- Ubuntu/Debian LTS com `systemd` e `incus-agent`.
- Docker Engine + Docker Compose nativos.
- Toolchains comuns (`git`, `curl`, `jq`, `ripgrep`, `gh`, runtimes base).
- Camada gráfica leve: `Xvfb` + gerenciador mínimo de janelas + `Chromium` + `Playwright` + servidor VNC/WebSockets (`x11vnc`/`websockify` ou equivalente).
- `litchi-vm-agent` (serviço `systemd`) e `litchi-mcp`.
- CLIs de agentes suportados (`claude`, `codex`, `opencode`) com mecanismo de atualização controlada.

### 3.3 Project Blueprint (`litchi.yaml`) e Golden Snapshots

Para eliminar setups de 10 minutos por tarefa, o provisionamento funciona em **duas etapas** aproveitando **Copy-on-Write (ZFS / Btrfs / LVM thinpool)** do Incus:

1. **Build do Golden Snapshot (raro / em background):**
   - A partir da imagem base + `litchi.yaml` (no repositório ou configurado na UI), o Node constrói uma instância template do projeto: clona o repo, instala dependências de OS/linguagem, faz `docker compose pull`, preaquece caches e cria um **Golden Snapshot** imutável (ex: `proj-api@snap-20261208`).
   - Rebuilds do Golden Snapshot podem ser disparados manualmente, por agendamento ou automaticamente quando `litchi.yaml` / lockfiles mudam.
   - **Regra de segurança:** Nenhum segredo de runtime é gravado no Golden Snapshot.
2. **Clone por Tarefa (segundos):**
   - Ao iniciar uma tarefa, o Node clona o Golden Snapshot via CoW (~1–3s), aplica limites de CPU/RAM/disco, injeta segredos de dev em memória/runtime e executa apenas o hook rápido `start` (`git fetch`, `git checkout -b litchi/<id>`, subir serviços/DB).

#### Exemplo de `litchi.yaml`

```yaml
version: 1
name: my-saas-app

runtime:
  type: vm               # vm (KVM) | container (Incus system container)
  vcpu: 4
  memory: 8GiB
  disk: 40GiB
  node_tags: ["homelab"] # roteamento opcional para nós específicos
  timeout: 90m

build:
  packages: ["postgresql-client", "redis-tools"]
  commands:
    - "npm ci"
    - "docker compose pull"

start:
  commands:
    - "docker compose up -d postgres redis"
    - "npm run db:migrate"

services:
  - name: web
    command: "npm run dev -- --host 0.0.0.0 --port 3000"
    port: 3000
    preview: true

verify:
  commands:
    - "npm test"
    - "npm run typecheck"

agent:
  default_cli: "claude-code"
  browser: true
  max_budget_usd: 10.0
```

---

## 4. Ciclo de Vida de Sessões e VMs

O modelo padrão é **efêmero com hibernação inteligente**, com flag opcional de **ambiente persistente** para automações contínuas.

```mermaid
stateDiagram-v2
    [*] --> Queued
    Queued --> Provisioning: Node selecionado
    Provisioning --> Running: Clone CoW + start hook OK
    Provisioning --> Failed: Erro de setup

    Running --> NeedsHuman: Agente pediu ajuda / Takeover / Erro bloqueante
    NeedsHuman --> Running: Operador respondeu ou devolveu controle

    Running --> Verifying: Implementação concluída
    Verifying --> Running: Falha em teste/browser (auto-correção)
    Verifying --> ReadyForReview: PR aberto + evidências anexadas

    ReadyForReview --> Hibernated: Ocioso ou aguardando review (VM parada, RAM=0)
    Hibernated --> Running: Comentário no PR / ajuste pedido na UI
    ReadyForReview --> Completed: Merge / Aprovação
    Hibernated --> Completed: Merge / Arquivamento

    Completed --> Destroyed: VM removida (exceto persistent=true)
    Failed --> Hibernated: Inspeção opcional
    Failed --> Destroyed: Limpeza manual ou TTL
```

- **Hibernação (`Hibernated`):** A VM é parada (ou snapshotada em estado parado) no Incus. Consome **0% de CPU e 0 MB de RAM**, mantendo apenas o delta CoW em disco. Se você comentar no PR no dia seguinte, o Open Litchi acorda a mesma VM em segundos com todo o estado e banco intactos.
- **Ambientes persistentes (`persistent: true`):** Marcados explicitamente por automação/projeto (ex: monitoramento recorrente, bots de triagem ou manutenção contínua), reaproveitando a mesma VM entre execuções.

---

## 5. Harness de Agentes, Browser e Protocolo MCP

### 5.1 CLI Adapters (Agnóstico de Agente)

Dentro da VM, o `litchi-vm-agent` executa o CLI escolhido através de um **Adapter fino**:

- **Adapters planejados:** `claude-code`, `codex`, `opencode` (extensível via interface simples).
- **Duplo canal de observabilidade:**
  1. **Stream estruturado** (JSON/NDJSON nativo do CLI quando disponível) → alimenta a **Timeline** com plano, tool calls, arquivos alterados, erros e métricas de tokens.
  2. **PTY completo** → garante compatibilidade universal e permite abrir o **Terminal ao vivo** (`xterm.js`) na Web UI a qualquer momento.
- **Injeção automática de contexto:** Ao iniciar a sessão, o `litchi-vm-agent` configura automaticamente o servidor MCP local (`litchi-mcp`) para o CLI escolhido e injeta o prompt de sistema com regras do ambiente (como subir previews, usar o browser, reportar progresso e pedir ajuda).

### 5.2 Servidor MCP Local (`litchi-mcp`)

Expõe capacidades padronizadas para **qualquer** CLI compatível com MCP:

**Grupo Browser & Verificação (via Playwright + Xvfb):**
- `browser_navigate(url)` — abre URLs (incluindo `http://localhost:<port>` da própria VM).
- `browser_snapshot()` — captura árvore de acessibilidade / DOM resumido + screenshot.
- `browser_click(selector_or_ref)` / `browser_type(...)` / `browser_press(...)`.
- `browser_console_logs()` / `browser_network_logs()` — captura erros JS e falhas HTTP para autodebug.
- `browser_record_clip()` / `browser_screenshot(label)` — salva evidência visual diretamente na timeline da sessão.

**Grupo Orquestração & Human-in-the-Loop:**
- `litchi_report_progress(phase, summary)` — atualiza o card de progresso na Torre de Controle.
- `litchi_request_human_input(question, reason, needs_browser_takeover)` — pausa o turno, muda a sessão para `needs_human` e dispara notificação push (ex: "Preciso de login 2FA no staging" ou "Escolha entre abordagem A e B").
- `litchi_save_artifact(name, path, kind)` — anexa logs, screenshots, vídeos ou relatórios à sessão.
- `litchi_register_preview(name, port)` — registra uma porta HTTP da VM para gerar URL autenticada de preview na Web UI.

### 5.3 Acompanhamento Visual & Human Takeover

- O `Chromium` controlado pelo Playwright roda no display virtual `Xvfb` da VM.
- O fluxo visual é exposto sob demanda (lazy: só consome banda quando você abre a aba Browser na UI) via `noVNC` (com caminho aberto para WebRTC no futuro) através do túnel do Control Plane.
- **Modo Assistir vs. Takeover:** Por padrão, a visualização é somente leitura. Com um clique em **"Assumir Controle"**, o agente é pausado (ou aguarda liberação), você interage com mouse/teclado diretamente no browser da VM (ex: fazer login, resolver 2FA, testar um fluxo) e depois devolve o controle para o agente continuar na mesma sessão do browser.

---

## 6. Topologia Multi-Host e Rede

### 6.1 Conectividade Zero-NAT (Outbound)

- Cada `litchi-node` inicia uma **conexão persistente de saída** (WebSocket/gRPC sobre TLS com token de pareamento/mTLS) para o `litchi-server`.
- **Benefício direto:** Homelabs atrás de NAT residencial ou CGNAT não precisam abrir nenhuma porta no roteador. O `litchi-server` pode rodar numa VPS pública simples ou dentro de uma rede Tailscale privada.
- **Heartbeat e Scheduler:** Cada Node envia periodicamente capacidade livre (CPU, RAM, disco, VMs ativas, Golden Snapshots disponíveis e tags). O Control Plane roteia novas tarefas preferindo nós que já possuam o Golden Snapshot aquecido e recursos disponíveis.

### 6.2 Proxies Multiplexados no Control Plane

Todo acesso interativo do operador passa autenticado pelo Control Plane, multiplexado sobre o túnel outbound do Node:

1. **Terminal (PTY):** `Browser (xterm.js)` ↔ `litchi-server` ↔ `litchi-node` ↔ `litchi-vm-agent`.
2. **Browser ao vivo (noVNC):** `Browser (noVNC)` ↔ `litchi-server` ↔ `litchi-node` ↔ `websockify (VM)`.
3. **HTTP Preview:** `https://<session-id>-<port>.preview.<domain>` (ou path proxy) ↔ `litchi-server` ↔ `litchi-node` ↔ `VM:<port>`.

---

## 7. Automações, Gatilhos e Notificações

### 7.1 Gatilhos suportados na V1

| Gatilho | Exemplo de uso |
|---|---|
| **Web UI** | Abrir tarefa ad-hoc escolhendo projeto, prompt, agente CLI e node alvo. |
| **API REST / Webhooks** | Integrar scripts próprios, alertas de erro (Sentry/Grafana) ou pipelines externos. |
| **Cron Agendado** | Rotinas recorrentes por projeto (ex: "toda segunda-feira atualizar dependências, rodar testes + smoke test no browser e abrir PR"). |
| **GitHub (App / Webhook)** | Criar sessão ao adicionar label `litchi` numa Issue; acordar VM hibernada automaticamente quando você comentar num PR aberto pelo Open Litchi; investigar falhas de CI no PR. |

### 7.2 Notificações Push

Canais suportados na V1: **Telegram, Discord, Slack e Webhook genérico**.

Disparadas apenas em eventos acionáveis (para evitar ruído):
- `needs_human` (com a pergunta do agente e link direto para a sessão/browser takeover).
- `ready_for_review` (com resumo das mudanças, link do PR e quantidade de evidências).
- `failed` ou `budget_exceeded`.

---

## 8. Segurança, Segredos e Guardrails

Mesmo em uso single-operator, agentes autônomos em VMs com acesso à internet exigem proteção contra loops infinitos, ações destrutivas em Git e vazamento acidental de chaves:

1. **Cofre Criptografado no Control Plane:**
   - Secrets armazenados criptografados em repouso (AES-256-GCM com master key fornecida via env/arquivo no `litchi-server`).
   - Escopo global ou por projeto; injetados apenas na inicialização da VM (nunca persistidos em Golden Snapshots ou logs da timeline).
2. **Git Escopado e Seguro:**
   - Uso de tokens escopados por repositório (GitHub App installation token de curta duração ou PAT restrito).
   - Convenção obrigatória de branch dedicada (`litchi/<session-id>`) com bloqueio no wrapper/config contra `push` direto ou `force-push` em `main`/`master`.
3. **Limites de Infraestrutura e Execução:**
   - Quotas rígidas de vCPU, RAM e disco aplicadas diretamente na configuração da instância Incus.
   - Timeout máximo por sessão e por comando de verificação, com watchdog no `litchi-node`.
4. **Controle de Custo de LLM (Híbrido API + OAuth):**
   - **Proxy opcional de LLM API** no Control Plane/Node: a VM recebe um token efêmero por sessão apontando para o proxy, que injeta a API key real, contabiliza tokens/custo em tempo real e pausa a sessão se atingir `max_budget_usd`.
   - **Compatibilidade com OAuth/Assinaturas:** Para CLIs autenticados via login de conta (ex: Claude/Codex OAuth), suporte a injeção isolada do perfil de credenciais quando o operador optar por esse modo.

---

## 9. A Tela de Acompanhamento (Torre de Controle — Web UI)

Projetada para supervisão assíncrona ("Air Traffic Control"):

1. **Visão Geral da Frota (`/nodes`):**
   - Cards de cada Homelab/VPS/VM: status online/offline, uso de CPU/RAM/disco, lista de VMs rodando vs. hibernadas, Golden Snapshots presentes e botão de rebuild.
2. **Painel de Sessões (`/`):**
   - Filtros rápidos por estado (destaque no topo para **`Needs Human`** e **`Ready for Review`**).
   - Cada card mostra: projeto, título/prompt, node onde roda, CLI ativo, fase atual, tempo decorrido, custo estimado e link do PR.
3. **Detalhe da Sessão (`/sessions/:id`):**
   - **Coluna Principal — Timeline Estruturada:** eventos em tempo real (plano, passos do agente, comandos executados, screenshots do browser, perguntas ao humano, diff final e link do PR) + caixa de mensagem para guiar o agente ou responder `needs_human`.
   - **Painel Interativo (Abas):**
     - **Browser ao Vivo:** stream `noVNC` + botão **Assumir Controle / Devolver Controle** + logs de console/network.
     - **Terminal:** `xterm.js` conectado ao PTY do agente + botão para abrir shell auxiliar na mesma VM.
     - **Preview:** links clicáveis das portas HTTP registradas + status dos serviços.
     - **Diff & Artefatos:** diff visual git, lista de arquivos alterados e galeria de screenshots/logs coletados.
4. **Projetos & Automações (`/projects`, `/automations`, `/secrets`):**
   - Gestão de repositórios, visualização/override do `litchi.yaml`, triggers Cron/GitHub/Webhook, canais de notificação e cofre de segredos.

---

## 10. Modelo de Dados (Core Entities)

Entidades principais persistidas no SQLite/Postgres do Control Plane:

- **`nodes`**: `id`, `name`, `tags[]`, `status`, `capabilities_json` (CPU/RAM/disk/driver), `last_heartbeat_at`, `auth_token_hash`.
- **`projects`**: `id`, `name`, `repo_url`, `default_branch`, `blueprint_override_yaml`, `git_credential_id`, `created_at`.
- **`snapshots`**: `id`, `project_id`, `node_id`, `incus_snapshot_name`, `base_commit_sha`, `status`, `size_bytes`, `built_at`.
- **`sessions`**: `id`, `project_id`, `node_id`, `snapshot_id`, `trigger_type`, `trigger_ref`, `prompt`, `cli_adapter`, `state`, `persistent`, `branch_name`, `pr_url`, `vm_instance_name`, `budget_usd`, `spent_usd`, `started_at`, `hibernated_at`, `finished_at`.
- **`session_events`**: `id`, `session_id`, `seq`, `type` (`plan`, `tool_call`, `log`, `progress`, `human_request`, `human_reply`, `artifact`, `state_change`), `payload_json`, `created_at`.
- **`artifacts`**: `id`, `session_id`, `name`, `kind` (`screenshot`, `video`, `log`, `report`), `storage_path`, `mime_type`, `created_at`.
- **`previews`**: `id`, `session_id`, `name`, `vm_port`, `public_url`, `active`.
- **`secrets`**: `id`, `scope` (`global` | `project`), `project_id`, `key`, `ciphertext`, `nonce`, `updated_at`.
- **`automations`**: `id`, `project_id`, `name`, `kind` (`cron` | `github_issue` | `github_pr_comment` | `webhook`), `config_json`, `prompt_template`, `persistent`, `enabled`.
- **`notification_channels`**: `id`, `name`, `kind` (`telegram` | `discord` | `slack` | `webhook`), `config_ciphertext`, `events[]`, `enabled`.

---

## 11. Estrutura Proposta do Monorepo

```text
open_litchi/
├── docs/
│   └── SPEC.md                  # Esta especificação
├── cmd/
│   ├── litchi-server/           # Entrypoint do Control Plane (Go)
│   ├── litchi-node/             # Entrypoint do Node Daemon (Go)
│   └── litchi-vm-agent/         # Entrypoint do agente interno da VM (Go)
├── internal/
│   ├── controlplane/            # API, scheduler, automations, vault, llmproxy, proxies
│   ├── node/                    # Heartbeat, tunnel client, sandbox orchestration
│   ├── sandbox/                 # Interface SandboxDriver + implementação Incus
│   ├── vmagent/                 # PTY, CLI adapters (claude/codex/opencode), hooks
│   ├── protocol/                # Contratos compartilhados CP <-> Node <-> VM
│   └── store/                   # Migrations e repositórios SQLite/Postgres
├── packages/
│   ├── litchi-mcp/              # Servidor MCP + Playwright browser controller (TS)
│   └── web/                     # Torre de Controle (React + Vite + Tailwind + xterm + noVNC)
├── vm-image/                    # Scripts/Packer/cloud-init para gerar a imagem base Incus
└── deploy/                      # systemd units, Docker Compose do Control Plane, exemplos
```

---

## 12. Roadmap Incremental (M1 → M2 → M3)

### M1 — Vertical Slice (Single-Node Completo)
**Objetivo:** Abrir uma tarefa na Web UI, subir uma VM Incus real com browser, ver um agente CLI trabalhar, navegar na app, pedir ajuda ou concluir e poder assumir o browser/terminal ao vivo.

- [ ] Contratos de protocolo base (`litchi-server` ↔ `litchi-node` ↔ `litchi-vm-agent`).
- [ ] `SandboxDriver` para **Incus** (criar VM a partir da imagem base, start, stop, delete, exec, quotas básicas).
- [ ] Imagem base Open Litchi v0 (Linux + Docker + Xvfb + Chromium/Playwright + `litchi-vm-agent` + `litchi-mcp`).
- [ ] `litchi-mcp` v0: tools de browser (`navigate`, `snapshot`, `click`, `type`, `screenshot`, `console_logs`) + `report_progress` + `request_human_input`.
- [ ] Primeiro CLI Adapter completo (`claude-code` ou `opencode`) com stream de eventos + PTY.
- [ ] `litchi-server` com SQLite + proxy de PTY e noVNC.
- [ ] Web UI v0: lista de sessões, criar sessão, timeline em tempo real, terminal (`xterm.js`) e browser ao vivo (`noVNC`) com takeover.

### M2 — Frota Multi-Host, Velocidade & Ciclo de Vida Real
**Objetivo:** Conectar múltiplos homelabs/VPSs sem abrir portas, subir ambientes em segundos com Golden Snapshots e trabalhar com hibernação + previews HTTP.

- [ ] Conexão outbound segura (`litchi-node` → `litchi-server`) com pareamento por token/mTLS e painel de Frota (`/nodes`).
- [ ] Scheduler com roteamento por `node_tags`, afinidade de snapshot e recursos livres.
- [ ] Parser de `litchi.yaml` + pipeline de build e gestão de **Golden Snapshots** (CoW clones em segundos).
- [ ] Ciclo completo de **Hibernação e Resume** (parar VM ociosa, acordar mantendo diff/DB).
- [ ] **HTTP Preview Proxy** autenticado para portas expostas dentro das VMs.
- [ ] Adapters adicionais: completar trio **Claude Code + Codex + OpenCode** + visualizador de Diff git na UI.

### M3 — Automações, GitHub, Notificações & Guardrails
**Objetivo:** Tornar o sistema verdadeiramente autônomo no dia a dia, recebendo trabalho de fora, notificando por exceção e protegendo custos/credenciais.

- [ ] Integração **GitHub**: abrir PR automaticamente, disparar sessão por Issue/label e acordar VM hibernada ao comentar no PR.
- [ ] Engine de **Automações**: Cron agendado, Webhooks genéricos e suporte a ambientes `persistent: true`.
- [ ] **Notificações Push**: Telegram, Discord, Slack e Webhook (em `needs_human`, `ready_for_review`, `failed`).
- [ ] **Cofre Criptografado** de secrets (global/projeto) com injeção em runtime (fora dos snapshots).
- [ ] **Guardrails de Git & Custo**: bloqueio de push em `main`, proxy opcional de LLM API com contabilização e teto `max_budget_usd`.

---

## 13. Alvo de Validação Real (Benchmark M1 — "Golaço")

Para ancorar a M1 em um cenário real (e não em um "hello world"), o marco de validação ponta-a-ponta é rodar um projeto real de produção (ex: **`example-backend`**) em um host Linux/KVM (**Dell OptiPlex 3070 Micro**, `vps.tailnet.ts.net`), controlado remotamente via browser:

- **Fluxo alvo ("Golaço"):**
  1. Operador abre a Torre de Controle do Open Litchi no browser (via `tailscale serve`, ex: `https://vps.tailnet.ts.net:8448`, zero inbound público).
  2. Cria uma tarefa para o `example-backend` no node Linux/KVM.
  3. O `litchi-node` provisiona uma instância Incus isolada com toda a stack do projeto + `Xvfb/Chromium/Playwright`.
  4. O agente CLI instala/sobe o app, executa a tarefa, abre o browser interno para navegar/testar ponta-a-ponta e anexa evidências (prints/logs/PR), permitindo ao operador assistir e assumir o browser/terminal ao vivo.

### Restrições reais de um host co-hospedado (ex: Dell OptiPlex 3070 Micro)

A operação em um host compartilhado com outros serviços traz restrições concretas que impactam diretamente a M1:

1. **Orçamento de Hardware e Substituição de Agentes no Host:**
   - Host de referência: **i5-8400T (6c/6t, KVM suportado)**, **20GB RAM (`18Gi` úteis — ~10Gi livres)**, **SSD 231GB (~115–120GB livres)**, **sem no-break**, dividindo máquina com Docker/Coolify e outros serviços self-hosted.
   - **Consolidação:** Assim que o Open Litchi estiver funcional, agentes legados rodando diretamente no host podem ser desativados, liberando ainda mais RAM/CPU e eliminando execução no host com `sudo NOPASSWD`.
   - **Decisão prática de runtime:** Priorizar **VM KVM completa (`runtime.type: vm`)** para isolamento forte de kernel ("agente bem fechadinho na própria VM"), mantendo suporte opcional a `runtime.type: container` (*Incus system container* com `systemd` + `security.nesting=true`) caso algum nó futuro não tenha KVM ou exija maior densidade.
   - **Quotas e hibernação desde cedo:** `limits.memory`, `limits.cpu` e pool ZFS/Btrfs com teto explícito de disco são obrigatórios na M1 para proteger os apps de produção do host.
2. **Rede, Firewall e Isolamento Estrito da VM (`DOCKER-USER` + UFW + Tailscale):**
   - Acesso segue a convenção loopback + tailnet: `litchi-server` em **`127.0.0.1:<porta>` + `tailscale serve`** (zero porta pública).
   - **Atenção Incus + Docker no mesmo host:** O Docker define política `DROP` na chain `FORWARD`, exigindo regra explícita permitindo tráfego de saída da bridge Incus apenas para a internet pública (WAN).
   - **Contenção estrita de rede na bridge Incus:** Instâncias isoladas são **explicitamente bloqueadas** (firewall/ACL do Incus + host) de alcançar:
     - o próprio host (`127.0.0.1` e IP do gateway exceto DHCP/DNS),
     - a LAN local (`192.168.1.0/24` / RFC1918),
     - a rede Tailscale (`100.64.0.0/10`),
     - e as bridges Docker de produção (`coolify`, etc.).
   - Comunicação entre `litchi-vm-agent` e `litchi-node` ocorre preferencialmente via canal dedicado (ex: `incus exec` / `vsock`), sem dar acesso de rede ao host.

---

## 14. Pontos em Aberto para Fechar ao Iniciar a M1

Antes de escrever o primeiro código da M1, restam apenas 3 micro-decisões de implementação:

1. **Stack e blueprint do projeto alvo (`example-backend`):** Definir quais serviços o repositório exige (linguagem, banco, filas, frontend/porta de browser) para já desenhar o `litchi.yaml` real.
2. **Primeiro CLI Adapter da M1:** Começar validando o vertical slice com **Claude Code**, **OpenCode** ou **Codex**?
3. **Empacotamento da imagem base Incus:** Construir via script reproduzível (`incus launch` + provisionamento + `incus publish`), `Packer` (plugin Incus) ou `distrobuilder`?
