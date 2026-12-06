import http from 'node:http';
import { URL } from 'node:url';

const port = Number(process.env.PORT || 18888);
const host = '127.0.0.1';

let issues = [];
let nextIssueId = 1;

function sendJSON(res, status, payload) {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' });
  res.end(JSON.stringify(payload));
}

function sendHTML(res, status, html) {
  res.writeHead(status, { 'Content-Type': 'text/html; charset=utf-8' });
  res.end(html);
}

function readJSONBody(req) {
  return new Promise((resolve) => {
    const chunks = [];
    req.on('data', (chunk) => chunks.push(chunk));
    req.on('end', () => {
      try {
        const raw = Buffer.concat(chunks).toString('utf8');
        resolve(raw ? JSON.parse(raw) : {});
      } catch {
        resolve({});
      }
    });
  });
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url || '/', `http://${host}:${port}`);
  const path = url.pathname;

  if (path === '/health') {
    return sendJSON(res, 200, { ok: true, service: 'assay-templates-fixture' });
  }

  if (path.startsWith('/analytics/')) {
    res.writeHead(204);
    return res.end();
  }

  if (path === '/login') {
    return sendHTML(
      res,
      200,
      `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>NextShop Login</title></head>
<body>
  <main>
    <h1>Sign in to NextShop</h1>
    <form id="login-form">
      <label for="email-input">Email</label>
      <input id="email-input" data-testid="login-email" placeholder="qa@example.dev" type="email" />
      <label for="password-input">Password</label>
      <input id="password-input" data-testid="login-password" type="password" />
      <button id="login-submit" data-testid="login-submit-btn" type="button">Sign in</button>
    </form>
    <div id="login-error" role="alert"></div>
  </main>
  <script>
    fetch('/analytics/pageview?route=/login').catch(() => {});
    document.getElementById('login-submit').addEventListener('click', async () => {
      const email = document.getElementById('email-input').value.trim();
      const password = document.getElementById('password-input').value;
      const resp = await fetch('/api/auth/login', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ email, password })
      });
      if (!resp.ok) {
        document.getElementById('login-error').textContent = 'Invalid credentials';
        return;
      }
      sessionStorage.setItem('assay_user', email);
      sessionStorage.setItem('checkout_total', '$49.00');
      window.location.href = '/checkout';
    });
  </script>
</body>
</html>`,
    );
  }

  if (path === '/api/auth/login' && req.method === 'POST') {
    const body = await readJSONBody(req);
    if (!body.email || !body.password) {
      return sendJSON(res, 401, { ok: false, error: 'missing_credentials' });
    }
    return sendJSON(res, 200, { ok: true, user: body.email });
  }

  if (path === '/checkout') {
    return sendHTML(
      res,
      200,
      `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>NextShop Checkout</title></head>
<body>
  <main>
    <h1>Checkout</h1>
    <p>Total: <strong id="checkout-total" data-testid="checkout-total">$49.00</strong></p>
    <div>
      <label for="promo-input">Promo code</label>
      <input id="promo-input" data-testid="promo-input" placeholder="LAUNCH20" />
      <button id="apply-promo-btn" data-testid="apply-promo-btn" type="button">Apply</button>
    </div>
    <button id="complete-order-btn" data-testid="complete-order-btn" type="button">Complete Order</button>
  </main>
  <script>
    const totalEl = document.getElementById('checkout-total');
    totalEl.textContent = sessionStorage.getItem('checkout_total') || '$49.00';
    document.getElementById('apply-promo-btn').addEventListener('click', async () => {
      const code = document.getElementById('promo-input').value.trim();
      const resp = await fetch('/api/promo', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code })
      });
      if (resp.ok) {
        const data = await resp.json();
        totalEl.textContent = data.newTotal;
        sessionStorage.setItem('checkout_total', data.newTotal);
      }
    });
    document.getElementById('complete-order-btn').addEventListener('click', async () => {
      const total = totalEl.textContent;
      const resp = await fetch('/api/orders', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ total })
      });
      if (resp.ok) {
        const data = await resp.json();
        window.location.href = '/orders/confirmed?id=' + encodeURIComponent(data.orderId) + '&total=' + encodeURIComponent(data.total);
      }
    });
  </script>
</body>
</html>`,
    );
  }

  if (path === '/api/promo' && req.method === 'POST') {
    const body = await readJSONBody(req);
    const total = String(body.code || '').toUpperCase() === 'LAUNCH20' ? '$39.20' : '$49.00';
    return sendJSON(res, 200, { ok: true, code: body.code || '', newTotal: total });
  }

  if (path === '/api/orders' && req.method === 'POST') {
    const body = await readJSONBody(req);
    return sendJSON(res, 200, { ok: true, orderId: 'ORD-LAUNCH-01', total: body.total || '$39.20' });
  }

  if (path === '/orders/confirmed') {
    const orderId = url.searchParams.get('id') || 'ORD-LAUNCH-01';
    const total = url.searchParams.get('total') || '$39.20';
    return sendHTML(
      res,
      200,
      `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Order Confirmed</title></head>
<body>
  <main>
    <h1 data-testid="order-confirmation">Order confirmed (#${orderId})</h1>
    <p>Charged: <strong data-testid="order-paid-total">${total}</strong></p>
  </main>
</body>
</html>`,
    );
  }

  if (path === '/issues') {
    // Reset in-memory state when a fresh suite loads /issues so parallel/repeated runs are deterministic.
    issues = [];
    nextIssueId = 1;
    return sendHTML(
      res,
      200,
      `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Linear-Style Issue Board</title></head>
<body>
  <main>
    <h1>Issue Board</h1>
    <p data-testid="issue-count">0 active</p>
    <div>
      <label for="issue-title-input">Issue title</label>
      <input id="issue-title-input" data-testid="issue-title-input" placeholder="Describe issue" />
      <button id="create-issue-btn" data-testid="create-issue-btn" type="button">Create Issue</button>
    </div>
    <ul id="issue-list" data-testid="issue-list"></ul>
  </main>
  <script>
    fetch('/analytics/board_open').catch(() => {});
    async function renderIssues() {
      const resp = await fetch('/api/issues');
      const data = await resp.json();
      const countEl = document.querySelector('[data-testid="issue-count"]');
      const listEl = document.getElementById('issue-list');
      countEl.textContent = data.issues.length + ' active';
      listEl.innerHTML = '';
      for (const item of data.issues) {
        const li = document.createElement('li');
        const titleSpan = document.createElement('span');
        titleSpan.textContent = item.title + ' ';
        const badge = document.createElement('span');
        badge.setAttribute('data-testid', 'issue-status-badge');
        badge.textContent = item.status;
        const progBtn = document.createElement('button');
        progBtn.type = 'button';
        progBtn.setAttribute('data-testid', 'start-progress-btn');
        progBtn.textContent = 'Start Progress';
        progBtn.onclick = async () => {
          await fetch('/api/issues/' + item.id, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ status: 'In Progress' })
          });
          await renderIssues();
        };
        const archBtn = document.createElement('button');
        archBtn.type = 'button';
        archBtn.setAttribute('data-testid', 'archive-issue-btn');
        archBtn.textContent = 'Archive Issue';
        archBtn.onclick = async () => {
          await fetch('/api/issues/' + item.id, { method: 'DELETE' });
          await renderIssues();
        };
        li.append(titleSpan, badge, ' ', progBtn, ' ', archBtn);
        listEl.appendChild(li);
      }
    }
    document.getElementById('create-issue-btn').addEventListener('click', async () => {
      const title = document.getElementById('issue-title-input').value.trim();
      await fetch('/api/issues', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ title })
      });
      document.getElementById('issue-title-input').value = '';
      await renderIssues();
    });
  </script>
</body>
</html>`,
    );
  }

  if (path === '/api/issues' && req.method === 'GET') {
    return sendJSON(res, 200, { issues });
  }

  if (path === '/api/issues' && req.method === 'POST') {
    const body = await readJSONBody(req);
    const created = {
      id: nextIssueId++,
      title: String(body.title || 'Untitled Issue'),
      status: 'Todo',
    };
    issues.push(created);
    return sendJSON(res, 201, created);
  }

  if (path.startsWith('/api/issues/') && req.method === 'PATCH') {
    const id = Number(path.split('/').pop());
    const body = await readJSONBody(req);
    const target = issues.find((it) => it.id === id);
    if (!target) {
      return sendJSON(res, 404, { error: 'not_found' });
    }
    if (body.status) {
      target.status = String(body.status);
    }
    return sendJSON(res, 200, target);
  }

  if (path.startsWith('/api/issues/') && req.method === 'DELETE') {
    const id = Number(path.split('/').pop());
    issues = issues.filter((it) => it.id !== id);
    return sendJSON(res, 200, { deleted: id });
  }

  if (path === '/flaky-quarantine') {
    return sendHTML(
      res,
      200,
      `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Quarantined Route</title></head>
<body>
  <main>
    <h1 data-testid="quarantine-banner">Legacy banner migrating</h1>
  </main>
</body>
</html>`,
    );
  }

  return sendJSON(res, 404, { error: 'not_found', path });
});

server.listen(port, host, () => {
  console.log(`assay templates fixture listening on http://${host}:${port}`);
});
