const $ = (s) => document.querySelector(s);
const $$ = (s) => [...document.querySelectorAll(s)];
let sessions = [];
let qrTimer;

async function request(url, options = {}) {
  const response = await fetch(url, { ...options, headers: { ...(options.headers || {}) } });
  const type = response.headers.get('content-type') || '';
  const body = type.includes('application/json') ? await response.json() : null;
  if (!response.ok) throw new Error(body?.error || `HTTP ${response.status}`);
  return body;
}

function toast(message, error = false) {
  const el = $('#toast');
  el.textContent = message;
  el.className = `toast show${error ? ' error' : ''}`;
  clearTimeout(el._timer);
  el._timer = setTimeout(() => el.className = 'toast', 3400);
}

async function loadHealth() {
  try { await request('/healthz'); $('#health').textContent = '● Service online'; }
  catch { $('#health').textContent = '● Service offline'; }
}

async function loadSessions() {
  const result = await request('/api/v1/sessions');
  sessions = result.data || [];
  renderStats();
  renderSessions();
  renderSessionSelects();
}

function renderStats() {
  $('#stat-total').textContent = sessions.length;
  $('#stat-connected').textContent = sessions.filter(s => s.connected).length;
  $('#stat-pending').textContent = sessions.filter(s => s.has_qr && !s.connected).length;
}

function renderSessions() {
  const root = $('#sessions');
  root.innerHTML = '';
  $('#sessions-empty').hidden = sessions.length > 0;
  sessions.forEach(item => {
    const card = document.createElement('article');
    card.className = 'session-card';
    const canQR = item.has_qr;
    card.innerHTML = `
      <div class="session-card-head">
        <div><h3>${escapeHTML(item.name)}</h3><div class="session-meta">${escapeHTML(item.jid || 'Belum tertaut')}</div></div>
        <span class="badge ${escapeHTML(item.status)}">${escapeHTML(item.status)}</span>
      </div>
      ${item.last_error ? `<div class="session-meta">${escapeHTML(item.last_error)}</div>` : ''}
      <div class="card-actions">
        ${canQR ? `<button data-action="qr" data-name="${escapeHTML(item.name)}">Lihat QR</button>` : ''}
        <button class="secondary" data-action="connect" data-name="${escapeHTML(item.name)}">${item.logged_in ? 'Connect' : 'Buat QR'}</button>
        <button class="secondary" data-action="disconnect" data-name="${escapeHTML(item.name)}">Disconnect</button>
        <button class="danger" data-action="delete" data-name="${escapeHTML(item.name)}">Logout & hapus</button>
      </div>`;
    root.appendChild(card);
  });
}

function renderSessionSelects() {
  const connected = sessions.filter(s => s.logged_in);
  $$('.session-select').forEach(select => {
    const current = select.value;
    select.innerHTML = connected.length
      ? connected.map(s => `<option value="${escapeHTML(s.name)}">${escapeHTML(s.name)} ${s.connected ? '●' : '○'}</option>`).join('')
      : '<option value="">Belum ada sesi login</option>';
    if (connected.some(s => s.name === current)) select.value = current;
  });
}

$('#session-form').addEventListener('submit', async event => {
  event.preventDefault();
  try {
    const name = $('#session-name').value.trim();
    await request('/api/v1/sessions', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({name}) });
    $('#session-name').value = '';
    await loadSessions();
    toast('Sesi dibuat. Tunggu QR muncul.');
    setTimeout(loadSessions, 1200);
  } catch (err) { toast(err.message, true); }
});

$('#sessions').addEventListener('click', async event => {
  const button = event.target.closest('button[data-action]');
  if (!button) return;
  const {action, name} = button.dataset;
  try {
    if (action === 'qr') return openQR(name);
    if (action === 'delete' && !confirm(`Logout dan hapus sesi ${name}?`)) return;
    if (action === 'delete') await request(`/api/v1/sessions/${encodeURIComponent(name)}`, {method:'DELETE'});
    else await request(`/api/v1/sessions/${encodeURIComponent(name)}/${action}`, {method:'POST'});
    await loadSessions();
    if (action === 'connect') setTimeout(loadSessions, 1200);
    toast(`Aksi ${action} berhasil.`);
  } catch (err) { toast(err.message, true); }
});

$('#text-form').addEventListener('submit', async event => {
  event.preventDefault();
  const target = event.currentTarget;
  const form = new FormData(target);
  try {
    const result = await request('/api/v1/messages/text', {
      method:'POST', headers:{'Content-Type':'application/json'},
      body:JSON.stringify({session:form.get('session'), to:form.get('to'), text:form.get('text')})
    });
    toast(`Pesan terkirim: ${result.message_id}`);
    target.elements.text.value = '';
    loadLogs();
  } catch (err) { toast(err.message, true); loadLogs(); }
});

$('#image-form').addEventListener('submit', async event => {
  event.preventDefault();
  const target = event.currentTarget;
  const form = new FormData(target);
  try {
    const result = await request('/api/v1/messages/image', {method:'POST', body:form});
    toast(`Gambar terkirim: ${result.message_id}`);
    target.elements.image.value = '';
    loadLogs();
  } catch (err) { toast(err.message, true); loadLogs(); }
});

async function loadLogs() {
  try {
    const result = await request('/api/v1/messages/recent?limit=20');
    $('#logs').innerHTML = (result.data || []).map(item => `<tr>
      <td>${new Date(item.created_at).toLocaleString('id-ID')}</td><td>${escapeHTML(item.session_name)}</td>
      <td>${escapeHTML(item.recipient)}</td><td>${escapeHTML(item.message_type)}</td>
      <td class="status-${escapeHTML(item.status)}">${escapeHTML(item.status)}</td>
      <td>${escapeHTML(item.whatsapp_message_id || item.error_message || '-')}</td></tr>`).join('');
  } catch (err) { toast(err.message, true); }
}

function openQR(name) {
  clearInterval(qrTimer);
  $('#qr-session').textContent = name;
  const refresh = () => $('#qr-image').src = `/api/v1/sessions/${encodeURIComponent(name)}/qr.png?t=${Date.now()}`;
  refresh();
  $('#qr-dialog').showModal();
  qrTimer = setInterval(async () => { refresh(); await loadSessions(); const s=sessions.find(x=>x.name===name); if(s?.connected) closeQR(); }, 4500);
}
function closeQR(){ clearInterval(qrTimer); $('#qr-dialog').close(); loadSessions(); }
$('#close-qr').addEventListener('click', closeQR);
$('#qr-dialog').addEventListener('close', () => clearInterval(qrTimer));
$('#refresh-logs').addEventListener('click', loadLogs);

function escapeHTML(value='') { const div=document.createElement('div'); div.textContent=String(value); return div.innerHTML; }

loadHealth(); loadSessions().catch(e=>toast(e.message,true)); loadLogs();
setInterval(() => loadSessions().catch(()=>{}), 10000);
