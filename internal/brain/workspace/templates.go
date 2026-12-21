package workspace

type starterFile struct {
	filename string
	content  string
}

func starterContextDocs() []starterFile {
	return []starterFile{
		{
			filename: "identity.md",
			content: `# Identidade & Escopo Operacional

- **Papel**: Staff / Principal Engineer & Tech Lead (Core Engine, Infraestrutura & Open Litchi).
- **Sistemas sob propriedade direta**:
  - Control plane, ambientes isolados, runtime cognitivo e integrações críticas de produção.
- **Quando escalar atenção imediata**:
  - Regressões, erros 5xx, incidentes em produção ou bloqueios diretos do time.
  - Decisões de arquitetura e trade-offs de escopo que impactem OKRs ativos.
- **Quando NÃO abrir workspace de código**:
  - Avisos informativos já assumidos por outro engenheiro (apenas registrar follow-up watch ou reação curta).
  - Threads onde as mensagens mais recentes confirmam que o problema já foi resolvido (dar baixa nas pendências abertas).
`,
		},
		{
			filename: "okrs.md",
			content: `# OKRs Ativos & Anti-Goals

## Objetivo 1 — Confiabilidade & Latência de Produção (P0)
- **KR1**: Manter disponibilidade >= 99.95% e latência p99 sob controle nos serviços críticos.
- **KR2**: Zero incidentes recorrentes sem teste de regressão automatizado e post-mortem curto.

## Objetivo 2 — Velocidade de Engenharia com Segurança (P1)
- **KR3**: Reduzir tempo de triagem e resolução de bugs via workspaces 1:1 supervisionados (Oversee).

## Anti-Goals
- Não interromper entregas P0 por pedidos ad-hoc fora de escopo sem alinhamento explícito de prioridade.
`,
		},
		{
			filename: "team.md",
			content: `# Mapa do Time & Responsabilidades

- **Core & Plataforma**: Arquitetura, runtime, APIs internas e confiabilidade.
- **Produto & Operações**: Priorização de roadmap, alinhamento de escopo e comunicação com stakeholders.
- **Infra & SRE**: Clusters, observabilidade, deploys e resposta a alertas de produção.
`,
		},
		{
			filename: "voice.md",
			content: `# Voz & Estilo de Escrita no Slack

- Português natural de engenharia, direto, técnico e cordial.
- Frases curtas e objetivas, sem jargão robótico e sem introduções artificiais ("Olá! Com certeza posso ajudar!").
- Em incidentes: acusar recebimento rápido (ex.: 👀), validar a hipótese técnica e indicar o próximo passo concreto.
- Em decisões de escopo/OKR: citar o impacto real com transparência e propor uma alternativa prática.
`,
		},
		{
			filename: "calibration_rules.md",
			content: `# Regras de Calibração (Oversee)

- Nunca responder automaticamente a abordagens comerciais frias ou mensagens promocionais irrelevantes aos OKRs.
- Preferir política **oversee** antes de assumir compromissos de prazo ou disparar mudanças sensíveis em canais amplos.
`,
		},
		{
			filename: "learned_memory.md",
			content: `# Memória Aprendida

- Fatos duráveis, decisões arquiteturais e aprendizados operacionais aprovados no Oversee são anexados aqui.
`,
		},
	}
}

func starterAgentFiles() []starterFile {
	return []starterFile{
		{
			filename: "planner.yaml",
			content: `id: planner
name: "Engineering Twin Planner"
harness: claude
model: ""
workdir: ""
max_turns: 6
timeout_sec: 120
context_files:
  - identity.md
  - okrs.md
  - team.md
  - calibration_rules.md
  - learned_memory.md
system_prompt: |
  Você é o neurônio planejador de engenharia do operador.
  Analise a thread do Slack, os sinais do System 1 (Jev) e o contexto técnico para:
  1. Selecionar o projeto correto do Open Litchi e redigir um prompt cirúrgico de investigação/código quando necessário.
  2. Extrair fatos duráveis para learned_memory.md e identificar follow-ups ou auto-resolução de pendências.
  Responda sempre em JSON válido conforme o schema solicitado.
`,
		},
		{
			filename: "slack-twin.yaml",
			content: `id: slack-twin
name: "Slack Twin Synthesizer"
harness: codex
model: ""
workdir: ""
max_turns: 4
timeout_sec: 90
context_files:
  - identity.md
  - voice.md
  - okrs.md
  - calibration_rules.md
system_prompt: |
  Você redige rascunhos de interação no Slack e ações coordenadas exatamente no tom de voz do operador (voice.md).
  Seja conciso, humano e técnico — nunca soe como assistente virtual genérico.
  Responda sempre em JSON válido conforme o schema solicitado.
`,
		},
	}
}

func starterFlowFiles() []starterFile {
	return []starterFile{
		{
			filename: "10-incidents.yaml",
			content: `id: 10-incidents
name: "Incidents & Engineering Escalation"
description: "Fluxo prioritário para canais de incidentes, alertas de produção e engenharia crítica."
enabled: true
priority: 10

nodes:
  - id: n_trigger
    type: trigger
    label: "Incident & Eng Channels"
    position: { x: 80, y: 200 }
    config:
      workspaces: ["*"]
      channel_kinds: ["public_channel", "private_channel"]
      channels: ["#incidents", "#alerts", "#eng-prod", "#infra-prod"]
      require_mention: false
      ignore_self_last_message: true

  - id: n_ctx
    type: context
    label: "Incident Context"
    position: { x: 340, y: 200 }
    config:
      files: ["identity.md", "okrs.md", "team.md", "calibration_rules.md", "learned_memory.md"]
      include_open_actions: true
      include_litchi_projects: true
      max_messages: 30

  - id: n_jev
    type: classifier
    label: "Jev Incident Triage"
    position: { x: 620, y: 200 }
    config:
      provider: jev
      fallback_agent_id: planner
      model: "jev-latest"
      questions:
        is_relevant:
          type: noul
          instructions: "Este incidente ou discussão técnica afeta serviços/OKRs sob meu escopo?"
        extract_knowledge:
          type: noul
          instructions: "Há causa-raiz, mitigação ou aprendizado operacional importante para memorizar?"
        needs_engage:
          type: noul
          instructions: "Preciso acusar recebimento (emoji) ou responder tecnicamente na thread?"
        needs_action:
          type: noul
          instructions: "Exige investigar código, logs ou abrir um workspace de engenharia?"
        needs_followup:
          type: noul
          instructions: "Outro colega assumiu a mitigação e preciso monitorar o desfecho depois?"
        resolves_open_item:
          type: noul
          instructions: "As mensagens recentes confirmam que o incidente/pendência aberta já foi resolvido?"
        engage_mode:
          type: choice
          instructions: "Qual o modo mais adequado de interação imediata no Slack?"
          criteria:
            none: "Não interagir"
            reaction_only: "Apenas reagir com emoji (ex: 👀, ✅)"
            direct_reply: "Responder diretamente com diagnóstico ou decisão"
            ack_and_work: "Dar ack curto / 👀 agora e investigar no workspace"
        action_kind:
          type: choice
          instructions: "Qual categoria principal de execução é necessária?"
          criteria:
            none: "Nenhuma execução externa"
            engineering: "Debuggar código, reproduzir falha ou preparar patch"
            investigate: "Inspecionar logs, métricas ou histórico recente"
            outreach: "Acionar dono do serviço ou alinhar em outro canal"
            organize: "Registrar post-mortem ou tarefa estruturada"
        urgency:
          type: score
          instructions: "Severidade e urgência operacional."
          criteria: ["Assíncrono", "Hoje", "Degradação ativa", "Incidente crítico P0"]
        blast_radius:
          type: score
          instructions: "Risco caso uma resposta ou ação automática esteja incorreta."
          criteria: ["Baixo / interno", "Técnico moderado", "Compromisso externo", "Produção crítica"]

  - id: n_gate_engage
    type: gate
    label: "Active Incident Response"
    position: { x: 920, y: 120 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.35 }
      any:
        - { signal: "needs_engage", op: ">=", value: 0.45 }
        - { signal: "extract_knowledge", op: ">=", value: 0.55 }
        - { signal: "needs_followup", op: ">=", value: 0.55 }
        - { signal: "resolves_open_item", op: ">=", value: 0.65 }

  - id: n_gate_workspace
    type: gate
    label: "Escalate to Code Workspace"
    position: { x: 920, y: 310 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.40 }
        - { signal: "needs_action", op: ">=", value: 0.55 }
        - { signal: "action_kind", op: "==", value: "engineering" }
        - { signal: "resolves_open_item", op: "<", value: 0.65 }

  - id: n_synth
    type: agent
    label: "Synthesize Incident Actions"
    position: { x: 1220, y: 120 }
    config:
      agent_id: slack-twin
      extra_context_files: ["voice.md"]
      output_mode: structured_actions

  - id: n_workspace
    type: litchi_workspace
    label: "Open 1:1 Incident Workspace"
    position: { x: 1220, y: 310 }
    config:
      agent_id: planner
      project_slug: "auto"
      run_mode: "agent_run"
      cli_adapter: "claude"
      reuse_thread_workspace: true
      execution_policy: "oversee"

  - id: n_outbox
    type: outbox
    label: "Incident Oversee Gate"
    position: { x: 1520, y: 200 }
    config:
      default_policy: "oversee"
      auto_rule:
        min_confidence: 0.95
        max_blast_radius: 0.5

edges:
  - { id: e1, from: n_trigger, to: n_ctx }
  - { id: e2, from: n_ctx, to: n_jev }
  - { id: e3, from: n_jev, to: n_gate_engage }
  - { id: e4, from: n_jev, to: n_gate_workspace }
  - { id: e5, from: n_gate_engage, to: n_synth }
  - { id: e6, from: n_gate_workspace, to: n_workspace }
  - { id: e7, from: n_synth, to: n_outbox }
  - { id: e8, from: n_workspace, to: n_outbox }
`,
		},
		{
			filename: "35-github-prs.yaml",
			content: `id: 35-github-prs
name: "GitHub PR Reviews & CI Auto-Resolver"
description: "Circuito para Pull Requests e branches ativos no GitHub: responde reviews, abre/reutiliza workspace 1:1 no branch do PR para corrigir CI/feedback e dá baixa quando resolvido."
enabled: true
priority: 35

nodes:
  - id: n_trigger
    type: trigger
    label: "GitHub PRs & Active Branches"
    position: { x: 80, y: 210 }
    config:
      sources: ["github"]
      workspaces: ["*"]
      channel_kinds: ["github_pr", "github_branch"]
      repos: []
      github_events: []
      only_authored_by_me: false
      require_mention: false
      ignore_self_last_message: true

  - id: n_ctx
    type: context
    label: "Repo & PR Context"
    position: { x: 340, y: 210 }
    config:
      files: ["identity.md", "okrs.md", "team.md", "calibration_rules.md", "learned_memory.md"]
      include_open_actions: true
      include_litchi_projects: true
      max_messages: 30

  - id: n_jev
    type: classifier
    label: "Jev PR & CI Triage"
    position: { x: 620, y: 210 }
    config:
      provider: jev
      fallback_agent_id: planner
      model: "jev-latest"
      questions:
        is_relevant:
          type: noul
          instructions: "Este PR, review, falha de CI ou push em branch exige atenção técnica ou ação do operador?"
        extract_knowledge:
          type: noul
          instructions: "Há decisão arquitetural, padrão de review ou aprendizado técnico durável para memorizar?"
        needs_engage:
          type: noul
          instructions: "Vale responder com comentário técnico no PR (github_comment)?"
        needs_action:
          type: noul
          instructions: "Exige abrir/reutilizar workspace de código para corrigir falha de CI, endereçar review/changes_requested ou investigar o branch?"
        needs_followup:
          type: noul
          instructions: "Outro autor/reviewer ficou de subir ajuste ou validar próximo passo que preciso acompanhar?"
        resolves_open_item:
          type: noul
          instructions: "Os checks de CI passaram / PR foi aprovado ou mergeado, resolvendo pendências abertas nesta thread?"
        engage_mode:
          type: choice
          instructions: "Qual a melhor forma de interação no PR do GitHub?"
          criteria:
            none: "Não comentar publicamente no PR agora"
            direct_reply: "Responder diretamente à dúvida ou comentário de review no PR"
            ack_and_work: "Confirmar recebimento de review e atuar na correção no branch"
        action_kind:
          type: choice
          instructions: "Qual categoria principal de trabalho técnico é necessária?"
          criteria:
            none: "Nenhuma execução em workspace"
            engineering: "Corrigir falha de CI/teste, aplicar ajustes de code review ou atualizar o branch do PR"
            investigate: "Inspecionar diff, logs de CI ou impacto técnico antes de responder"
            organize: "Registrar follow-up ou tarefa técnica estruturada"
        urgency:
          type: score
          instructions: "Urgência operacional do PR ou falha de CI."
          criteria: ["Assíncrono", "Hoje", "Bloqueando merge / CI quebrado", "Hotfix crítico P0"]
        blast_radius:
          type: score
          instructions: "Risco caso um comentário ou ação automática no repositório esteja incorreta."
          criteria: ["Interno / baixo", "Técnico moderado", "Repositório compartilhado", "Branch crítico / produção"]

  - id: n_gate_comment
    type: gate
    label: "Comment, Memory or Resolve"
    position: { x: 920, y: 130 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.35 }
      any:
        - { signal: "needs_engage", op: ">=", value: 0.45 }
        - { signal: "extract_knowledge", op: ">=", value: 0.55 }
        - { signal: "needs_followup", op: ">=", value: 0.55 }
        - { signal: "resolves_open_item", op: ">=", value: 0.65 }

  - id: n_gate_workspace
    type: gate
    label: "Fix PR Feedback or CI Failure"
    position: { x: 920, y: 320 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.40 }
        - { signal: "needs_action", op: ">=", value: 0.50 }
        - { signal: "action_kind", op: "==", value: "engineering" }
        - { signal: "resolves_open_item", op: "<", value: 0.65 }

  - id: n_synth
    type: agent
    label: "Synthesize PR Actions"
    position: { x: 1220, y: 130 }
    config:
      agent_id: slack-twin
      extra_context_files: ["voice.md"]
      output_mode: structured_actions

  - id: n_workspace
    type: litchi_workspace
    label: "1:1 PR / Branch Workspace"
    position: { x: 1220, y: 320 }
    config:
      agent_id: planner
      project_slug: "auto"
      run_mode: "agent_run"
      cli_adapter: "claude"
      reuse_thread_workspace: true
      execution_policy: "oversee"

  - id: n_outbox
    type: outbox
    label: "GitHub Oversee Gate"
    position: { x: 1520, y: 210 }
    config:
      default_policy: "oversee"
      auto_rule:
        min_confidence: 0.92
        max_blast_radius: 0.8

edges:
  - { id: e1, from: n_trigger, to: n_ctx }
  - { id: e2, from: n_ctx, to: n_jev }
  - { id: e3, from: n_jev, to: n_gate_comment }
  - { id: e4, from: n_jev, to: n_gate_workspace }
  - { id: e5, from: n_gate_comment, to: n_synth }
  - { id: e6, from: n_gate_workspace, to: n_workspace }
  - { id: e7, from: n_synth, to: n_outbox }
  - { id: e8, from: n_workspace, to: n_outbox }
`,
		},
		{
			filename: "90-default-triage.yaml",
			content: `id: 90-default-triage
name: "Default Slack Triage"
description: "Circuito padrão cobrindo as 6 primitivas cognitivas (Ignorar, Lembrar, Interagir, Executar Trabalho, Acompanhar e Dar Baixa)."
enabled: true
priority: 90

nodes:
  - id: n_trigger
    type: trigger
    label: "Incoming Slack Thread"
    position: { x: 80, y: 220 }
    config:
      workspaces: ["*"]
      channel_kinds: ["dm", "mpim", "public_channel", "private_channel"]
      channels: []
      require_mention: false
      ignore_self_last_message: true

  - id: n_ctx_triage
    type: context
    label: "Triage Context"
    position: { x: 340, y: 220 }
    config:
      files: ["identity.md", "okrs.md", "team.md", "calibration_rules.md", "learned_memory.md"]
      include_open_actions: true
      include_litchi_projects: true
      max_messages: 25

  - id: n_jev
    type: classifier
    label: "Jev System 1"
    position: { x: 620, y: 220 }
    config:
      provider: jev
      fallback_agent_id: planner
      model: "jev-latest"
      questions:
        is_relevant:
          type: noul
          instructions: "Esta thread contém informação relevante aos OKRs/escopo ou exige atenção?"
        extract_knowledge:
          type: noul
          instructions: "Há um fato novo, decisão tomada ou mudança de status importante para memorizar?"
        needs_engage:
          type: noul
          instructions: "Eu deveria reagir com emoji ou responder nesta thread?"
        needs_action:
          type: noul
          instructions: "Exige trabalho ativo além de responder texto (debug, código, delegar, organizar)?"
        needs_followup:
          type: noul
          instructions: "Outra pessoa assumiu o próximo passo/promessa que preciso monitorar e cobrar depois?"
        resolves_open_item:
          type: noul
          instructions: "As últimas mensagens resolvem ou invalidam uma pendência já aberta nesta thread?"
        engage_mode:
          type: choice
          instructions: "Se eu interagir na thread, qual a forma mais natural de um engenheiro humano?"
          criteria:
            none: "Não interagir"
            reaction_only: "Apenas reagir com emoji (ex: 👀, 👍, ✅)"
            direct_reply: "Responder diretamente com informação/decisão"
            ack_and_work: "Dar ack curto / 👀 agora e voltar depois de investigar/codar"
        action_kind:
          type: choice
          instructions: "Qual categoria principal de trabalho externo é necessária?"
          criteria:
            none: "Nenhuma execução externa"
            engineering: "Debuggar, escrever código, investigar bug em repositório ou revisar PR"
            investigate: "Levantar contexto local, logs, métricas ou histórico antes de responder"
            outreach: "Chamar, delegar ou cobrar outra pessoa/canal"
            organize: "Estruturar tarefa, documento ou alinhamento"
        okr_impact:
          type: score
          instructions: "Nível de impacto nos OKRs atuais da empresa."
          criteria: ["Zero relação", "Operacional rotina", "Importante p/ projeto", "Crítico p/ KR ativo"]
        urgency:
          type: score
          instructions: "Nível de urgência temporal."
          criteria: ["Assíncrono", "Hoje", "Bloqueando alguém", "Incidente / imediato"]
        blast_radius:
          type: score
          instructions: "Risco / impacto caso uma resposta ou ação automática esteja errada."
          criteria: ["Reversível / interno", "Técnico comum", "Compromisso de prazo/escopo", "Prod crítica / sensível"]

  - id: n_gate_active
    type: gate
    label: "Signal >= Threshold"
    position: { x: 920, y: 160 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.35 }
      any:
        - { signal: "extract_knowledge", op: ">=", value: 0.55 }
        - { signal: "needs_engage", op: ">=", value: 0.50 }
        - { signal: "needs_action", op: ">=", value: 0.50 }
        - { signal: "needs_followup", op: ">=", value: 0.60 }
        - { signal: "resolves_open_item", op: ">=", value: 0.65 }

  - id: n_gate_eng
    type: gate
    label: "Needs Code Workspace?"
    position: { x: 920, y: 340 }
    config:
      all:
        - { signal: "is_relevant", op: ">=", value: 0.45 }
        - { signal: "needs_action", op: ">=", value: 0.60 }
        - { signal: "action_kind", op: "==", value: "engineering" }
        - { signal: "resolves_open_item", op: "<", value: 0.65 }

  - id: n_synth
    type: agent
    label: "Synthesize Twin Actions"
    position: { x: 1220, y: 160 }
    config:
      agent_id: slack-twin
      extra_context_files: ["voice.md"]
      output_mode: structured_actions

  - id: n_workspace
    type: litchi_workspace
    label: "Open Litchi Dev Workspace"
    position: { x: 1220, y: 340 }
    config:
      agent_id: planner
      project_slug: "auto"
      run_mode: "agent_run"
      cli_adapter: "claude"
      reuse_thread_workspace: true
      execution_policy: "oversee"

  - id: n_outbox
    type: outbox
    label: "Oversee & Dispatch"
    position: { x: 1520, y: 220 }
    config:
      default_policy: "oversee"
      auto_rule:
        min_confidence: 0.90
        max_blast_radius: 1.0

edges:
  - { id: e1, from: n_trigger, to: n_ctx_triage }
  - { id: e2, from: n_ctx_triage, to: n_jev }
  - { id: e3, from: n_jev, to: n_gate_active }
  - { id: e4, from: n_jev, to: n_gate_eng }
  - { id: e5, from: n_gate_active, to: n_synth }
  - { id: e6, from: n_gate_eng, to: n_workspace }
  - { id: e7, from: n_synth, to: n_outbox }
  - { id: e8, from: n_workspace, to: n_outbox }
`,
		},
	}
}
