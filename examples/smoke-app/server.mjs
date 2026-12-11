#!/usr/bin/env node
// Zero-dependency Open Litchi smoke-test web app.
// Provides deterministic interactive UI state (counter + task checklist) and
// a JSON /health endpoint for verifying Playwright MCP, noVNC takeover, and
// Control Plane HTTP Preview proxying end-to-end.

import http from 'node:http';
import crypto from 'node:crypto';

const HOST = process.env.HOST || '0.0.0.0';
const PORT = Number(process.env.PORT || 3000);
const STARTED_AT = Date.now();

const state = {
  counter: 0,
  tasks: [
    {
      id: 'seed-1',
      title: 'Boot isolated Open Litchi sandbox',
      done: true,
      createdAt: new Date(STARTED_AT).toISOString(),
    },
    {
      id: 'seed-2',
      title: 'Verify live Playwright browser and noVNC takeover',
      done: false,
      createdAt: new Date(STARTED_AT).toISOString(),
    },
  ],
};

function sendJSON(res, status, payload) {
  const body = JSON.stringify(payload);
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    'X-Content-Type-Options': 'nosniff',
  });
  res.end(body);
}

function readJSONBody(req) {
  return new Promise((resolve, reject) => {
    let raw = '';
    req.on('data', (chunk) => {
      raw += chunk;
      if (raw.length > 64 * 1024) {
        reject(new Error('payload too large'));
        req.destroy();
      }
    });
    req.on('end', () => {
      if (!raw.trim()) {
        resolve({});
        return;
      }
      try {
        resolve(JSON.parse(raw));
      } catch {
        reject(new Error('invalid JSON body'));
      }
    });
    req.on('error', reject);
  });
}

function renderHTML() {
  return `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <title>Open Litchi — Smoke Test Workbench</title>
  <style>
    :root {
      color-scheme: dark;
      --bg: #0b0f17;
      --panel: #131a26;
      --panel-alt: #1a2333;
      --border: #253147;
      --text: #e6edf7;
      --muted: #93a4bd;
      --accent: #f43f5e;
      --accent-soft: rgba(244, 63, 94, 0.16);
      --ok: #22c55e;
      --ok-soft: rgba(34, 197, 94, 0.15);
    }
    * { box-sizing: border-box; }
    body {
      margin: 0;
      font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
      background: radial-gradient(circle at top, #151f33 0%, var(--bg) 55%);
      color: var(--text);
      min-height: 100vh;
      padding: 32px 20px;
    }
    .container {
      max-width: 820px;
      margin: 0 auto;
      display: grid;
      gap: 20px;
    }
    header {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 16px;
      flex-wrap: wrap;
      padding: 20px 24px;
      background: var(--panel);
      border: 1px solid var(--border);
      border-radius: 14px;
    }
    h1 {
      margin: 0;
      font-size: 1.35rem;
      letter-spacing: -0.02em;
    }
    .subtitle {
      margin: 4px 0 0;
      color: var(--muted);
      font-size: 0.9rem;
    }
    .pill {
      display: inline-flex;
      align-items: center;
      gap: 8px;
      padding: 6px 12px;
      border-radius: 999px;
      font-size: 0.82rem;
      font-weight: 600;
      background: var(--ok-soft);
      color: #86efac;
      border: 1px solid rgba(34, 197, 94, 0.35);
      text-decoration: none;
    }
    .dot {
      width: 8px;
      height: 8px;
      border-radius: 50%;
      background: var(--ok);
    }
    .grid {
      display: grid;
      grid-template-columns: 260px 1fr;
      gap: 20px;
    }
    @media (max-width: 720px) {
      .grid { grid-template-columns: 1fr; }
    }
    .card {
      background: var(--panel);
      border: 1px solid var(--border);
      border-radius: 14px;
      padding: 20px;
    }
    .card h2 {
      margin: 0 0 12px;
      font-size: 0.95rem;
      text-transform: uppercase;
      letter-spacing: 0.06em;
      color: var(--muted);
    }
    .counter-display {
      font-size: 3.4rem;
      font-weight: 700;
      font-variant-numeric: tabular-nums;
      text-align: center;
      padding: 18px 0;
      margin: 8px 0 16px;
      background: var(--panel-alt);
      border: 1px solid var(--border);
      border-radius: 12px;
    }
    .btn-row {
      display: flex;
      gap: 8px;
    }
    button {
      cursor: pointer;
      border: 1px solid var(--border);
      background: var(--panel-alt);
      color: var(--text);
      padding: 9px 14px;
      border-radius: 9px;
      font-size: 0.9rem;
      font-weight: 600;
      transition: background 120ms ease, border-color 120ms ease;
    }
    button:hover {
      background: #243147;
      border-color: #3a4c6b;
    }
    button.primary {
      background: var(--accent);
      border-color: var(--accent);
      color: #fff;
    }
    button.primary:hover {
      background: #e11d48;
      border-color: #e11d48;
    }
    .btn-row button { flex: 1; }
    form.add-form {
      display: flex;
      gap: 8px;
      margin-bottom: 14px;
    }
    input[type="text"] {
      flex: 1;
      background: var(--panel-alt);
      border: 1px solid var(--border);
      color: var(--text);
      border-radius: 9px;
      padding: 10px 12px;
      font-size: 0.92rem;
    }
    input[type="text"]:focus {
      outline: 2px solid var(--accent);
      outline-offset: 1px;
    }
    .toolbar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 10px;
      flex-wrap: wrap;
      margin-bottom: 12px;
      font-size: 0.85rem;
      color: var(--muted);
    }
    .filters {
      display: flex;
      gap: 6px;
    }
    .filters button {
      padding: 5px 10px;
      font-size: 0.8rem;
    }
    .filters button.active {
      background: var(--accent-soft);
      border-color: var(--accent);
      color: #fda4af;
    }
    ul.tasks {
      list-style: none;
      padding: 0;
      margin: 0;
      display: grid;
      gap: 8px;
    }
    li.task {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 10px;
      padding: 10px 12px;
      background: var(--panel-alt);
      border: 1px solid var(--border);
      border-radius: 10px;
    }
    li.task label {
      display: flex;
      align-items: center;
      gap: 10px;
      flex: 1;
      cursor: pointer;
    }
    li.task.done .task-title {
      text-decoration: line-through;
      color: var(--muted);
    }
    .task-delete {
      padding: 4px 9px;
      font-size: 0.78rem;
      color: var(--muted);
    }
    .task-delete:hover {
      color: #fda4af;
      border-color: var(--accent);
    }
    .empty {
      text-align: center;
      color: var(--muted);
      padding: 18px;
      font-size: 0.9rem;
    }
    .activity {
      padding: 14px 18px;
      background: var(--panel);
      border: 1px solid var(--border);
      border-radius: 12px;
      display: flex;
      justify-content: space-between;
      align-items: center;
      gap: 12px;
      font-size: 0.86rem;
      color: var(--muted);
    }
    .activity strong { color: var(--text); }
  </style>
</head>
<body>
  <main class="container">
    <header>
      <div>
        <h1>Open Litchi — Smoke Test Workbench</h1>
        <p class="subtitle">Zero-dependency app for testing VM previews, Playwright MCP tools, and live browser takeover.</p>
      </div>
      <a id="health-pill" class="pill" href="health" data-testid="health-pill">
        <span class="dot"></span>
        <span>Healthy</span>
      </a>
    </header>

    <section class="grid">
      <div class="card">
        <h2>Counter</h2>
        <div id="counter-value" class="counter-display" data-testid="counter-value">0</div>
        <div class="btn-row">
          <button id="btn-dec" type="button" data-testid="counter-dec">-1</button>
          <button id="btn-inc" class="primary" type="button" data-testid="counter-inc">+1</button>
          <button id="btn-reset" type="button" data-testid="counter-reset">Reset</button>
        </div>
      </div>

      <div class="card">
        <h2>Task Checklist</h2>
        <form id="task-form" class="add-form">
          <input id="task-input" name="title" type="text" placeholder="Add a smoke test task..." autocomplete="off" />
          <button id="btn-add-task" class="primary" type="submit">Add Task</button>
        </form>
        <div class="toolbar">
          <span id="task-summary" data-testid="task-summary">0 / 0 completed</span>
          <div class="filters" role="group" aria-label="Filter tasks">
            <button id="filter-all" type="button" class="active" data-filter="all">All</button>
            <button id="filter-active" type="button" data-filter="active">Active</button>
            <button id="filter-done" type="button" data-filter="done">Done</button>
          </div>
        </div>
        <ul id="task-list" class="tasks" data-testid="task-list"></ul>
      </div>
    </section>

    <footer class="activity">
      <span>Last action: <strong id="activity-log" data-testid="activity-log">Loaded initial state</strong></span>
      <span id="state-badge" data-testid="state-badge">0 tasks</span>
    </footer>
  </main>

  <script>
    const baseHref = window.location.href.endsWith('/') ? window.location.href : window.location.href + '/';
    const apiUrl = (path) => new URL(path, baseHref).toString();

    let currentFilter = 'all';
    let currentState = { counter: 0, tasks: [] };

    const counterEl = document.getElementById('counter-value');
    const taskListEl = document.getElementById('task-list');
    const taskSummaryEl = document.getElementById('task-summary');
    const activityEl = document.getElementById('activity-log');
    const stateBadgeEl = document.getElementById('state-badge');
    const taskInputEl = document.getElementById('task-input');

    function setActivity(msg) {
      activityEl.textContent = msg;
    }

    function render() {
      counterEl.textContent = String(currentState.counter);
      const doneCount = currentState.tasks.filter((t) => t.done).length;
      const total = currentState.tasks.length;
      taskSummaryEl.textContent = doneCount + ' / ' + total + ' completed';
      stateBadgeEl.textContent = 'counter=' + currentState.counter + ', tasks=' + total;

      const visible = currentState.tasks.filter((t) => {
        if (currentFilter === 'active') return !t.done;
        if (currentFilter === 'done') return t.done;
        return true;
      });

      taskListEl.innerHTML = '';
      if (visible.length === 0) {
        const empty = document.createElement('li');
        empty.className = 'empty';
        empty.textContent = 'No tasks match this filter.';
        taskListEl.appendChild(empty);
        return;
      }

      for (const task of visible) {
        const li = document.createElement('li');
        li.className = 'task' + (task.done ? ' done' : '');
        li.dataset.taskId = task.id;

        const label = document.createElement('label');
        const cb = document.createElement('input');
        cb.type = 'checkbox';
        cb.className = 'task-toggle';
        cb.checked = task.done;
        cb.addEventListener('change', () => toggleTask(task.id, cb.checked));

        const span = document.createElement('span');
        span.className = 'task-title';
        span.textContent = task.title;

        label.appendChild(cb);
        label.appendChild(span);

        const delBtn = document.createElement('button');
        delBtn.type = 'button';
        delBtn.className = 'task-delete';
        delBtn.textContent = 'Remove';
        delBtn.addEventListener('click', () => deleteTask(task.id, task.title));

        li.appendChild(label);
        li.appendChild(delBtn);
        taskListEl.appendChild(li);
      }
    }

    async function refreshState(actionLabel) {
      const res = await fetch(apiUrl('api/state'));
      currentState = await res.json();
      render();
      if (actionLabel) setActivity(actionLabel);
    }

    async function updateCounter(payload, label) {
      const res = await fetch(apiUrl('api/counter'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      currentState = await res.json();
      render();
      setActivity(label + ' -> ' + currentState.counter);
    }

    async function addTask(title) {
      const res = await fetch(apiUrl('api/tasks'), {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ title }),
      });
      if (!res.ok) return;
      const created = await res.json();
      await refreshState('Added task "' + created.title + '"');
    }

    async function toggleTask(id, done) {
      await fetch(apiUrl('api/tasks/' + encodeURIComponent(id)), {
        method: 'PATCH',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ done }),
      });
      await refreshState((done ? 'Completed' : 'Reopened') + ' task ' + id);
    }

    async function deleteTask(id, title) {
      await fetch(apiUrl('api/tasks/' + encodeURIComponent(id)), { method: 'DELETE' });
      await refreshState('Removed task "' + title + '"');
    }

    document.getElementById('btn-inc').addEventListener('click', () => updateCounter({ delta: 1 }, 'Incremented counter'));
    document.getElementById('btn-dec').addEventListener('click', () => updateCounter({ delta: -1 }, 'Decremented counter'));
    document.getElementById('btn-reset').addEventListener('click', () => updateCounter({ reset: true }, 'Reset counter'));

    document.getElementById('task-form').addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const title = taskInputEl.value.trim();
      if (!title) return;
      taskInputEl.value = '';
      await addTask(title);
    });

    for (const btn of document.querySelectorAll('.filters button')) {
      btn.addEventListener('click', () => {
        currentFilter = btn.dataset.filter;
        for (const other of document.querySelectorAll('.filters button')) {
          other.classList.toggle('active', other === btn);
        }
        render();
        setActivity('Filtered tasks: ' + currentFilter);
      });
    }

    refreshState('Loaded initial state').catch((err) => setActivity('Error: ' + err.message));
  </script>
</body>
</html>`;
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url || '/', `http://${req.headers.host || 'localhost'}`);
  const path = url.pathname;
  const method = req.method || 'GET';

  try {
    if (method === 'GET' && path === '/health') {
      const doneCount = state.tasks.filter((t) => t.done).length;
      return sendJSON(res, 200, {
        ok: true,
        service: 'litchi-smoke-app',
        counter: state.counter,
        tasks_total: state.tasks.length,
        tasks_done: doneCount,
        uptime_sec: Math.floor((Date.now() - STARTED_AT) / 1000),
      });
    }

    if (method === 'GET' && (path === '/' || path === '/index.html')) {
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Cache-Control': 'no-store',
      });
      res.end(renderHTML());
      return;
    }

    if (method === 'GET' && path === '/api/state') {
      return sendJSON(res, 200, state);
    }

    if (method === 'POST' && path === '/api/counter') {
      const body = await readJSONBody(req);
      if (body.reset === true) {
        state.counter = 0;
      } else if (typeof body.delta === 'number' && Number.isFinite(body.delta)) {
        state.counter += Math.trunc(body.delta);
      } else {
        return sendJSON(res, 400, { error: 'provide numeric delta or reset=true' });
      }
      return sendJSON(res, 200, state);
    }

    if (method === 'POST' && path === '/api/tasks') {
      const body = await readJSONBody(req);
      const title = typeof body.title === 'string' ? body.title.trim() : '';
      if (!title) {
        return sendJSON(res, 400, { error: 'title is required' });
      }
      const task = {
        id: crypto.randomUUID().slice(0, 8),
        title: title.slice(0, 200),
        done: false,
        createdAt: new Date().toISOString(),
      };
      state.tasks.push(task);
      return sendJSON(res, 201, task);
    }

    const taskMatch = path.match(/^\/api\/tasks\/([^/]+)$/);
    if (taskMatch) {
      const id = decodeURIComponent(taskMatch[1]);
      const idx = state.tasks.findIndex((t) => t.id === id);
      if (idx === -1) {
        return sendJSON(res, 404, { error: 'task not found' });
      }

      if (method === 'PATCH') {
        const body = await readJSONBody(req);
        if (typeof body.done === 'boolean') {
          state.tasks[idx].done = body.done;
        } else {
          state.tasks[idx].done = !state.tasks[idx].done;
        }
        return sendJSON(res, 200, state.tasks[idx]);
      }

      if (method === 'DELETE') {
        const [removed] = state.tasks.splice(idx, 1);
        return sendJSON(res, 200, { deleted: removed.id });
      }
    }

    sendJSON(res, 404, { error: 'not found' });
  } catch (err) {
    sendJSON(res, 400, { error: err instanceof Error ? err.message : 'bad request' });
  }
});

server.listen(PORT, HOST, () => {
  console.log(`litchi-smoke-app listening on http://${HOST}:${PORT}`);
});

for (const sig of ['SIGINT', 'SIGTERM']) {
  process.on(sig, () => {
    server.close(() => process.exit(0));
  });
}
