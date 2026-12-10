// ClusterDeck — web UI (vanilla JS, no build step).
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (s) => String(s ?? '').replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]));
const enc = encodeURIComponent;

const state = {
  info: null,
  clusters: [],
  mgmtErrors: {},       // management clusters whose clusters could not be listed
  mgmt: null,           // management cluster of the cluster being viewed
  filters: { health: [], ns: [], mgmt: [], search: '', ...JSON.parse(localStorage.getItem('capi.filters') || '{}') },
  refresh: null,        // refresh function of the current view
  tree: null,
  selected: null,
  detailTab: 'tree',
  showInfra: localStorage.getItem('capi.showInfra') !== '0',
  access: {},           // role of the user on each management cluster (from /api/managements)
  envs: {},             // environment of each management cluster
};

// ---------------- access rights (per environment) ----------------
// Elements with data-need="viewer|operator|admin" need that role on their management cluster: data-m on the
// element or an ancestor, "*" for any, else the management cluster of the current page. data-need="hub": hub
// administrators. The server enforces the same rules: this only hides what would be refused.
const LEVEL = { none: 0, viewer: 1, operator: 2, admin: 3 };
const roleOn = (m) => (state.info?.user?.hubAdmin ? 'admin' : state.access[m] || 'none');
function allowed(need, m) {
  if (!state.info) return false;
  if (state.info.readOnlyMode && need !== 'viewer') return false; // READ_ONLY=1 on the server
  if (need === 'hub') return !!state.info.user?.hubAdmin;
  if (m === '*') return Object.keys(state.access).some((k) => LEVEL[roleOn(k)] >= LEVEL[need]);
  return LEVEL[roleOn(m)] >= LEVEL[need];
}
function gate(root = document.body) {
  $$('[data-need]', root).forEach((el) => {
    const m = el.dataset.m || el.closest('[data-m]')?.dataset.m || state.mgmt || '';
    el.classList.toggle('no-access', !allowed(el.dataset.need, m));
  });
}
let gateQueued = false;
new MutationObserver(() => {
  if (gateQueued) return;
  gateQueued = true;
  queueMicrotask(() => { gateQueued = false; gate(); });
}).observe(document.body, { childList: true, subtree: true });

const envTag = (env) => (env ? `<span class="env-tag env-${esc(env)}">${esc(env)}</span>` : '<span class="env-tag none" title="No environment: only hub administrators and default roles apply">no env</span>');
// A first guess from a name like capi-mgmt-prd or kind-capi-mgmt-recette.
const guessEnv = (name) => (String(name).toLowerCase().match(/(?:^|[-_])(dev|test|qa|recette|staging|preprod|prd|prod)$/) || [])[1] || '';
const knownEnvs = () => [...new Set(Object.values(state.envs).filter(Boolean))].sort();
const envDatalist = () => `<datalist id="envList">${[...new Set([...knownEnvs(), 'dev', 'recette', 'prd'])].map((e) => `<option value="${esc(e)}">`).join('')}</datalist>`;

// ---------------- utilities ----------------
// Every per-cluster call goes to its management cluster (spoke) on the hub.
const mp = (m) => `/api/m/${enc(m)}`;
async function api(path, opts = {}) {
  const write = opts.method && opts.method !== 'GET';
  const res = await fetch(path, {
    ...opts,
    // The server requires JSON for every change (CSRF protection).
    headers: write ? { 'Content-Type': 'application/json' } : undefined,
    body: write ? JSON.stringify(opts.body ?? {}) : undefined,
  });
  const ct = res.headers.get('content-type') || '';
  const data = ct.includes('json') ? await res.json() : await res.text();
  // Built-in accounts: the session ended (expired, password changed, account disabled) → sign-in page.
  if (res.status === 401 && (!state.info || state.info.authMode === 'local') && !path.startsWith('/api/account')) {
    location.href = `/login?rd=${enc(location.hash || '')}`;
    await new Promise(() => {}); // the page is leaving
  }
  if (!res.ok) throw new Error(data?.error || data || res.statusText);
  return data;
}

function toast(msg, err = false) {
  const t = document.createElement('div');
  t.className = `toast${err ? ' err' : ''}`;
  t.textContent = msg;
  $('#toasts').appendChild(t);
  setTimeout(() => t.remove(), err ? 8000 : 4000);
}

function age(ts) {
  if (!ts) return '—';
  const s = Math.max(0, (Date.now() - new Date(ts)) / 1000);
  if (s < 60) return `${Math.floor(s)}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h${String(Math.floor((s % 3600) / 60)).padStart(2, '0')}`;
  return `${Math.floor(s / 86400)}d`;
}

const HEALTH_LABEL = { Healthy: 'Healthy', Progressing: 'Progressing', Degraded: 'Degraded', Suspended: 'Suspended', Missing: 'Missing', Unknown: 'Unknown' };
const HEALTH_ORDER = ['Healthy', 'Progressing', 'Degraded', 'Suspended', 'Missing', 'Unknown'];
// Always offered in the Health filter, even when no cluster is in that state (the others only when present).
const MAIN_HEALTH = ['Healthy', 'Progressing', 'Degraded'];

function healthIcon(h) {
  const c = 'var(--hc)';
  const paths = {
    Healthy: `<circle cx="8" cy="8" r="7" fill="${c}"/><path d="M4.6 8.2l2.2 2.2 4.6-4.7" stroke="#fff" stroke-width="1.8" fill="none" stroke-linecap="round"/>`,
    // Static on purpose: a spinner that never stops (a cluster stuck in Progressing) is noise, not information.
    Progressing: `<circle cx="8" cy="8" r="6" stroke="${c}" stroke-opacity=".25" stroke-width="2.4" fill="none"/><path d="M8 2a6 6 0 1 1-6 6" stroke="${c}" stroke-width="2.4" fill="none" stroke-linecap="round"/>`,
    Degraded: `<circle cx="8" cy="8" r="7" fill="${c}"/><path d="M5.3 5.3l5.4 5.4M10.7 5.3l-5.4 5.4" stroke="#fff" stroke-width="1.8" stroke-linecap="round"/>`,
    Suspended: `<circle cx="8" cy="8" r="7" fill="${c}"/><path d="M6.2 5v6M9.8 5v6" stroke="#fff" stroke-width="1.8" stroke-linecap="round"/>`,
    Missing: `<path d="M8 1.5l7 12.5H1z" fill="${c}"/><path d="M8 6v4M8 11.8v.2" stroke="#fff" stroke-width="1.7" stroke-linecap="round"/>`,
    Unknown: `<circle cx="8" cy="8" r="7" fill="${c}"/><path d="M6.2 6.2a1.9 1.9 0 1 1 2.6 1.8c-.5.2-.8.6-.8 1.2M8 11.6v.2" stroke="#fff" stroke-width="1.6" fill="none" stroke-linecap="round"/>`,
  };
  return `<svg class="hicon h-${h}" viewBox="0 0 16 16" aria-label="${HEALTH_LABEL[h] || h}">${paths[h] || paths.Unknown}</svg>`;
}
const healthBadge = (h, label) => `<span class="health h-${h}">${healthIcon(h)}${esc(label || HEALTH_LABEL[h] || h)}</span>`;

function bar(ready, desired) {
  const pct = desired ? Math.min(100, (ready / desired) * 100) : 0;
  const color = ready >= desired ? 'var(--healthy)' : 'var(--progressing)';
  return `<span class="bar"><span class="track"><span class="fill" style="width:${pct}%;background:${color}"></span></span>${ready}/${desired}</span>`;
}

const KIND_STYLE = [
  [/^Cluster$/, 'CL', '#0f2733'],
  [/ControlPlane$/, 'CP', '#6a4fb3'],
  [/^MachineDeployment$/, 'MD', '#0b8ea3'],
  [/^MachineSet$/, 'MS', '#2a9d8f'],
  [/^MachinePool$/, 'MP', '#0b8ea3'],
  [/^MachineHealthCheck$/, 'MHC', '#c0507a'],
  [/^Machine$/, 'M', '#3d6fb6'],
  [/ConfigTemplate$/, 'BT', '#8796a0'],
  [/Config$/, 'BC', '#8796a0'],
  [/MachineTemplate$/, 'MT', '#b0743a'],
  [/Machine$/, 'IM', '#e09f3e'],
  [/Cluster$/, 'IC', '#d9822b'],
];
function kindStyle(kind) {
  for (const [re, ab, col] of KIND_STYLE) if (re.test(kind)) return { ab, col };
  return { ab: kind.replace(/[a-z]/g, '').slice(0, 3) || '?', col: '#7d8b96' };
}
const CAPI_CORE = ['Cluster', 'MachineDeployment', 'MachineSet', 'MachinePool', 'Machine', 'MachineHealthCheck'];
const isInfraOrBootstrap = (n) => !CAPI_CORE.includes(n.kind) && !n.kind.endsWith('ControlPlane');

function setCrumbs(parts) {
  $('#crumbs').innerHTML = parts.map((p, i) => (i < parts.length - 1 && p.href
    ? `<a href="${p.href}">${esc(p.label)}</a><span class="sep">/</span>` : `<b>${esc(p.label)}</b>`)).join('');
}
function setNav(name) { $$('.sidebar a').forEach((a) => a.classList.toggle('active', a.dataset.nav === name)); }

// ---------------- condition messages ----------------
// Cluster API (v1beta2) writes nested lists: "* Machine m1:\n  * InfrastructureReady:\n    * CGroupsReady: …".
// Rendered as indented bullet lines (2 spaces = one level).
function condMsg(m) {
  if (!m) return '';
  if (!m.includes('\n') && !m.startsWith('* ')) return esc(m);
  return m.split('\n').filter((l) => l.trim()).map((line) => {
    const b = /^(\s*)\* (.*)$/.exec(line);
    if (!b) return `<div class="cm-line">${esc(line.trim())}</div>`;
    return `<div class="cm-line cm-item" style="padding-left:${Math.floor(b[1].length / 2) * 16 + 12}px">${esc(b[2])}</div>`;
  }).join('');
}
// One line (tiles): "Machine m1: InfrastructureReady: CGroupsReady: …".
function flatMsg(m) { return (m || '').split('\n').map((l) => l.replace(/^\s*\* /, '').trim()).filter(Boolean).join(' · '); }

// ---------------- Kubernetes quantities ----------------
// "10" → "10 vCPU", "500m" → "0.5 vCPU".
function fmtCpu(q) {
  if (!q) return '—';
  const n = /m$/.test(q) ? parseFloat(q) / 1000 : parseFloat(q);
  return Number.isFinite(n) ? `${+n.toFixed(2)} vCPU` : q;
}
// "16189764Ki" → "15.4 GiB" (binary and decimal suffixes, plain bytes).
function fmtMem(q) {
  if (!q) return '—';
  const m = /^([\d.]+(?:e[+-]?\d+)?)([KMGTPE]i?|k)?$/.exec(String(q));
  if (!m) return q;
  const pow = { k: 1e3, K: 1e3, M: 1e6, G: 1e9, T: 1e12, P: 1e15, E: 1e18, Ki: 2 ** 10, Mi: 2 ** 20, Gi: 2 ** 30, Ti: 2 ** 40, Pi: 2 ** 50, Ei: 2 ** 60 };
  let b = parseFloat(m[1]) * (m[2] ? pow[m[2]] : 1);
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];
  let i = 0;
  while (b >= 1024 && i < units.length - 1) { b /= 1024; i++; }
  return `${b >= 100 || i === 0 ? Math.round(b) : +b.toFixed(1)} ${units[i]}`;
}

// ---------------- modal ----------------
function openModal(title, bodyHtml, buttons) {
  $('#modal .modal').classList.remove('wide');
  $('#modalTitle').textContent = title;
  $('#modalBody').innerHTML = bodyHtml;
  const foot = $('#modalFoot');
  foot.innerHTML = '';
  for (const b of buttons) {
    const el = document.createElement('button');
    el.className = `btn ${b.cls || ''}`;
    el.textContent = b.label;
    if (b.id) el.id = b.id;
    el.onclick = async () => {
      if (!b.action) return closeModal();
      el.disabled = true;
      try { if ((await b.action()) !== false) closeModal(); } catch (e) { toast(e.message, true); } finally { el.disabled = false; }
    };
    foot.appendChild(el);
  }
  $('#modal').hidden = false;
  setTimeout(() => $('#modalBody input, #modalBody select, #modalBody textarea')?.focus(), 30);
}
function closeModal() { $('#modal').hidden = true; }
$('#modal').addEventListener('click', (e) => { if (e.target.id === 'modal' || e.target.closest('[data-close]')) closeModal(); });
document.addEventListener('keydown', (e) => { if (e.key === 'Escape') { if (!$('#modal').hidden) closeModal(); else closePanel(); } });

// ---------------- shared actions ----------------
async function openInstallCni(c) {
  const cc = await api(`${mp(c.management)}/clusterclasses`);
  const all = cc.helmAddons ? (await api('/api/addons/cni')).filter((a) => a.versions?.length) : [];
  if (c.cni?.upgradable) return openUpgradeCni(c, all.find((a) => a.name === c.cni.name));
  const crs = (cc.cnis || []).filter((o) => o.namespace === c.namespace);
  const helm = all;
  if (!crs.length && !helm.length) {
    openModal('Install a CNI', `<div class="alert info">No CNI is offered on ${esc(c.management)}. Install the Cluster API Add-on Provider for Helm there
      (<code>clusterctl init --addon helm</code>) to choose Calico or Cilium in any version, or apply a CNI manifest with the cluster's kubeconfig.</div>`, [{ label: 'Close' }]);
    return;
  }
  openModal(`Install a CNI in ${c.name}`, `
    <div class="field"><label>Network plugin</label><div style="display:flex;gap:6px">
      <select id="cniPick" style="flex:1">${helm.length ? `<optgroup label="Choose the version">${helm.map((a) => `<option value="helm:${esc(a.name)}" ${a.default ? 'selected' : ''}>${esc(a.displayName)}</option>`).join('')}</optgroup>` : ''}
        ${crs.length ? `<optgroup label="Fixed version (platform team)">${crs.map((o) => `<option value="crs:${esc(o.name)}">${esc(o.displayName)}</option>`).join('')}</optgroup>` : ''}</select>
      <select id="cniVer"></select></div>
    <div class="hint" id="cniPickHint"></div></div>`,
  [{ label: 'Cancel' }, { label: 'Install', cls: 'primary', action: async () => {
    const [kind, name] = $('#cniPick').value.split(':');
    const body = kind === 'helm' ? { name, version: $('#cniVer').value } : { name };
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/cni`, { method: 'POST', body });
    toast(r.message);
    loadTree(c.namespace, c.name);
  } }]);
  const changed = () => {
    const [kind, name] = $('#cniPick').value.split(':');
    $('#cniVer').hidden = kind !== 'helm';
    if (kind === 'helm') {
      const a = helm.find((x) => x.name === name);
      $('#cniVer').innerHTML = a.versions.map((v) => `<option>${esc(v)}</option>`).join('');
      $('#cniPickHint').textContent = `${a.description || ''} Installed by the Cluster API Add-on Provider for Helm (chart ${a.chartName}), with this cluster's pod CIDR.`;
    } else {
      const o = crs.find((x) => x.name === name);
      $('#cniPickHint').textContent = [o.description, o.podCidr ? `Expects the pod CIDR ${o.podCidr}.` : '', `Cluster API installs it once (ClusterResourceSet ${o.name}).`].filter(Boolean).join(' ');
    }
  };
  $('#cniPick').onchange = changed;
  changed();
}

// Upgrade of the CNI the console installed with Helm: the cluster's HelmChartProxies get the new version and the
// Add-on Provider for Helm runs "helm upgrade" in place. Newer versions only; the kind of CNI cannot change.
function openUpgradeCni(c, a) {
  if (!a) { toast(`${c.cni.name} is no longer in the CNI catalog, or its versions cannot be read`, true); return; }
  const newer = a.versions.filter((v) => cmpVersion(v, c.cni.version) > 0);
  if (!newer.length) {
    openModal(`${a.displayName} of ${c.name}`, `<div class="alert info">${esc(a.displayName)} <b>${esc(c.cni.version)}</b> is the newest version published.</div>`, [{ label: 'Close' }]);
    return;
  }
  const minorOfV = (v) => v.replace(/^v/, '').split('.').slice(0, 2).join('.');
  openModal(`Upgrade ${a.displayName} in ${c.name}`, `
    <div class="field"><label>Version</label><select id="cniUpVer">${newer.map((v) => `<option>${esc(v)}</option>`).join('')}</select>
      <div class="hint">Current: <b>${esc(c.cni.version)}</b>. The Add-on Provider for Helm upgrades the release in place (helm upgrade); the network plugin's pods restart one node at a time.</div></div>
    <div class="alert" id="cniUpWarn" hidden></div>`,
  [{ label: 'Cancel' }, { label: 'Upgrade', cls: 'primary', action: async () => {
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/cni`, { method: 'POST', body: { name: a.name, version: $('#cniUpVer').value } });
    toast(r.message);
    loadTree(c.namespace, c.name);
  } }]);
  const warn = () => {
    const [m0, n0] = minorOfV(c.cni.version).split('.').map(Number), [m1, n1] = minorOfV($('#cniUpVer').value).split('.').map(Number);
    const skip = m1 > m0 ? 'a major version' : n1 - n0 > 1 ? `${n1 - n0} minor versions` : '';
    $('#cniUpWarn').hidden = !skip;
    if (skip) $('#cniUpWarn').innerHTML = `This skips ${skip}: check the upgrade notes of ${esc(a.displayName)} for supported paths first.`;
  };
  $('#cniUpVer').onchange = warn;
  warn();
}

function cmpVersion(a, b) {
  const p = (v) => (v || '').replace(/^v/, '').split('.').map((x) => parseInt(x, 10) || 0);
  const [x, y] = [p(a), p(b)];
  for (let i = 0; i < 3; i++) if ((x[i] || 0) !== (y[i] || 0)) return (x[i] || 0) - (y[i] || 0);
  return 0;
}

function confirmDelete(c) {
  openModal(`Delete cluster ${c.name}?`, `
    <div class="alert">This deletes cluster <b>${esc(c.namespace)}/${esc(c.name)}</b> and <b>all of its infrastructure</b> (machines, network, load balancer…). It cannot be undone.</div>
    <div class="field"><label>Type the cluster name to confirm</label><input id="delConfirm" placeholder="${esc(c.name)}" autocomplete="off"></div>`,
  [{ label: 'Cancel' }, { label: 'Delete', cls: 'danger solid', action: async () => {
    if ($('#delConfirm').value !== c.name) { toast('The name does not match', true); return false; }
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}`, { method: 'DELETE' });
    toast(r.message);
    state.refresh?.();
  } }]);
}

async function togglePause(c) {
  const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/pause`, { method: 'POST', body: { paused: !c.paused } });
  toast(r.message);
  state.refresh?.();
}

// ---------------- Kubernetes versions ----------------
// Versions for an infrastructure kind (CAPD: tags of the node image kindest/node, "strict"), cached for the page.
const kubeVersionCache = {};
function kubeVersions(infra) {
  const key = infra || '';
  kubeVersionCache[key] ||= api(`/api/kubernetes-versions?infra=${enc(key)}`).catch((e) => ({ versions: [], error: e.message }));
  return kubeVersionCache[key];
}
const minorOf = (v) => { const m = /^v?(\d+)\.(\d+)\./.exec(v || ''); return m ? `${m[1]}.${m[2]}` : ''; };
// Latest version of a minor in the list ("1.36" → "v1.36.4").
const latestOf = (list, minor) => list.find((v) => minorOf(v) === minor);
// Next upgrade: latest patch of the next minor, else a newer patch of the current minor. With a strict list (CAPD)
// and a current version without image (an upgrade stuck), the latest patch of the current minor; never a version
// absent from a strict list.
function suggestUpgrade(list, current, strict) {
  const m = /^v?(\d+)\.(\d+)\./.exec(current || '');
  if (!m) return list[0] || '';
  const sameMinor = latestOf(list, minorOf(current));
  if (strict && sameMinor && !list.includes(current)) return sameMinor;
  return latestOf(list, `${m[1]}.${Number(m[2]) + 1}`) || (sameMinor && sameMinor !== current ? sameMinor : '') || (strict ? current : bumpMinor(current));
}
// Suggestions only (the check still uses the whole list):
//  - creation: the latest patch of the 6 newest minors;
//  - upgrade from `current`: newer patches of its minor, and the latest patch of the next minor (one minor at a time).
function versionSuggestions(list, current) {
  const latest = [];
  for (const v of list) if (!latest.some((x) => minorOf(x) === minorOf(v))) latest.push(v);
  if (!current) return latest.slice(0, 6);
  const m = /^v?(\d+)\.(\d+)\.(\d+)/.exec(current);
  if (!m) return latest.slice(0, 6);
  const cur = [Number(m[1]), Number(m[2]), Number(m[3])];
  const next = latestOf(list, `${cur[0]}.${cur[1] + 1}`);
  const patches = list.filter((v) => {
    const x = /^v?(\d+)\.(\d+)\.(\d+)/.exec(v);
    return x && Number(x[1]) === cur[0] && Number(x[2]) === cur[1] && Number(x[3]) > cur[2];
  });
  return [...(next ? [next] : []), ...patches];
}

// Warning when a CAPD version has no node image (HTML, or '' when fine).
function versionWarning(vl, v) {
  if (!vl?.strict || !v || vl.versions.includes(v)) return '';
  const alt = latestOf(vl.versions, minorOf(v));
  return `No node image <b>kindest/node:${esc(v)}</b> for CAPD: the machines would wait for their container forever.${alt ? ` Use <a href="#" class="use-version" data-v="${esc(alt)}">${esc(alt)}</a> (latest ${esc(minorOf(v))}).` : ''}`;
}
// Wires an input: suggestions (datalist), warning under it. Returns a check to call before sending.
function wireVersion(input, vl, warnEl, overrideEl, current) {
  const dl = document.createElement('datalist');
  dl.id = `${input.id}List`;
  dl.innerHTML = versionSuggestions(vl.versions, current).map((v) => `<option value="${esc(v)}">`).join('');
  input.after(dl);
  input.setAttribute('list', dl.id);
  const show = () => {
    const w = versionWarning(vl, input.value.trim());
    warnEl.innerHTML = w;
    warnEl.hidden = !w;
    if (overrideEl) overrideEl.hidden = !w;
    warnEl.querySelector('.use-version')?.addEventListener('click', (e) => { e.preventDefault(); input.value = e.target.dataset.v; show(); });
  };
  input.addEventListener('input', show);
  show();
  return () => {
    if (versionWarning(vl, input.value.trim()) && !overrideEl?.querySelector('input')?.checked) throw new Error(`No node image kindest/node:${input.value.trim()}: choose an available version`);
  };
}
const overrideHtml = (id) => `<label class="check" id="${id}" hidden><input type="checkbox"> The ClusterClass uses its own node image: continue anyway</label>`;

async function openUpgrade(c) {
  const vl = await kubeVersions(c.infraKind);
  const suggested = suggestUpgrade(vl.versions, c.version, vl.strict);
  openModal(`Upgrade ${c.name}`, `
    <div class="alert info">${c.clusterClass
      ? `Cluster managed by ClusterClass <b>${esc(c.clusterClass)}</b>: the topology version will be changed; CAPI upgrades the control plane first, then the workers (rolling update).`
      : 'Cluster without a ClusterClass: the version will be applied to the control plane and the MachineDeployments. Make sure your infrastructure templates (images) are compatible.'}</div>
    <div class="form">
      <div class="field"><label>Current version</label><input value="${esc(c.version || '')}" disabled></div>
      <div class="field"><label>New version</label><input id="upVersion" placeholder="v1.34.0" value="${esc(suggested)}" autocomplete="off">
        <div class="hint">Upgrade one minor version at a time. ${vl.versions.length ? `Suggestions: ${esc(vl.source)}.` : vl.error ? `Version list unavailable (${esc(vl.error)}).` : ''}</div></div>
    </div>
    <div class="alert" id="upWarn" hidden></div>${overrideHtml('upOverride')}`,
  [{ label: 'Cancel' }, { label: 'Upgrade', cls: 'primary', action: async () => {
    check();
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/upgrade`, { method: 'POST', body: { version: $('#upVersion').value.trim() } });
    toast(r.message);
    state.refresh?.();
  } }]);
  const check = wireVersion($('#upVersion'), vl, $('#upWarn'), $('#upOverride'), c.version);
}
function bumpMinor(v) {
  const m = /^v(\d+)\.(\d+)\.\d+/.exec(v || '');
  return m ? `v${m[1]}.${Number(m[2]) + 1}.0` : '';
}

function kubeconfigUrl(c) { return `${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/kubeconfig`; }
const clusterHref = (c) => `#/m/${enc(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}`;

// ---------------- cluster list ----------------
function renderList() {
  setNav('clusters');
  setCrumbs([{ label: 'Clusters' }]);
  closePanel();
  $('#view').innerHTML = `
    <div class="toolbar">
      <a class="btn primary" data-need="admin" data-m="*" href="#/new">＋ New cluster</a>
      <button class="btn" id="btnRefresh">⟳ Refresh</button>
      <span class="spacer"></span>
      <input class="search" id="search" placeholder="Search clusters, versions, labels…" value="${esc(state.filters.search)}">
    </div>
    <div class="list-layout">
      <aside class="filters" id="filters"></aside>
      <section><div id="mgmtAlerts"></div><div class="stats" id="stats"></div><div id="tiles"><div class="loading">Loading…</div></div></section>
    </div>`;
  $('#search').oninput = (e) => { state.filters.search = e.target.value; saveFilters(); drawList(); };
  $('#btnRefresh').onclick = () => loadClusters(true);
  state.refresh = () => loadClusters();
  loadClusters();
}

function saveFilters() { localStorage.setItem('capi.filters', JSON.stringify(state.filters)); }

async function loadClusters(manual) {
  try {
    const r = await api('/api/clusters');
    state.clusters = r.clusters;
    state.mgmtErrors = r.errors || {};
    setLive(true);
    drawList();
    if (manual) toast('List refreshed');
  } catch (e) {
    setLive(false);
    const t = $('#tiles');
    if (t) t.innerHTML = `<div class="empty"><h3>Cannot reach the hub</h3><p>${esc(e.message)}</p></div>`;
  }
}

function matches(c) {
  const f = state.filters;
  if (f.health.length && !f.health.includes(c.health)) return false;
  if (f.ns.length && !f.ns.includes(c.namespace)) return false;
  if (f.mgmt.length && !f.mgmt.includes(c.management)) return false;
  const q = f.search.trim().toLowerCase();
  if (q) {
    const hay = [c.name, c.namespace, c.management, c.version, c.clusterClass, c.infraKind, c.phase, ...Object.entries(c.labels).map(([k, v]) => `${k}=${v}`)].join(' ').toLowerCase();
    if (!q.split(/\s+/).every((w) => hay.includes(w))) return false;
  }
  return true;
}

function drawList() {
  if (!$('#tiles')) return;
  const all = state.clusters;
  const list = all.filter(matches).sort((a, b) => a.management.localeCompare(b.management) || a.namespace.localeCompare(b.namespace) || a.name.localeCompare(b.name));
  const count = (key, val) => all.filter((c) => c[key] === val).length;
  const namespaces = [...new Set(all.map((c) => c.namespace))].sort();
  const mgmts = [...new Set([...all.map((c) => c.management), ...Object.keys(state.mgmtErrors)])].sort();
  const f = state.filters;
  $('#filters').innerHTML = `
    <h4>Health</h4>
    ${HEALTH_ORDER.filter((h) => MAIN_HEALTH.includes(h) || count('health', h) || f.health.includes(h)).map((h) => `
      <label><input type="checkbox" data-f="health" value="${h}" ${f.health.includes(h) ? 'checked' : ''}>${healthBadge(h)}<span class="count">${count('health', h)}</span></label>`).join('') || '<span class="muted">—</span>'}
    <h4>Management clusters</h4>
    ${mgmts.map((m) => `<label><input type="checkbox" data-f="mgmt" value="${esc(m)}" ${f.mgmt.includes(m) ? 'checked' : ''}>${esc(m)}${state.mgmtErrors[m] ? ` <span title="${esc(state.mgmtErrors[m])}">${healthIcon('Degraded')}</span>` : ''}<span class="count">${count('management', m)}</span></label>`).join('') || '<span class="muted">—</span>'}
    <h4>Namespaces</h4>
    ${namespaces.map((n) => `<label><input type="checkbox" data-f="ns" value="${esc(n)}" ${f.ns.includes(n) ? 'checked' : ''}>${esc(n)}<span class="count">${count('namespace', n)}</span></label>`).join('') || '<span class="muted">—</span>'}
    ${f.health.length || f.ns.length || f.mgmt.length || f.search ? '<button class="clear" id="clearF">Clear filters</button>' : ''}`;
  $$('#filters input').forEach((i) => (i.onchange = () => {
    const arr = state.filters[i.dataset.f];
    if (i.checked) arr.push(i.value); else arr.splice(arr.indexOf(i.value), 1);
    saveFilters(); drawList();
  }));
  $('#clearF')?.addEventListener('click', () => { state.filters = { health: [], ns: [], mgmt: [], search: '' }; $('#search').value = ''; saveFilters(); drawList(); });

  const tot = (k, sub) => all.reduce((a, c) => a + (c[k][sub] || 0), 0);
  $('#stats').innerHTML = `
    <div class="stat"><b>${all.length}</b><span>clusters</span></div>
    <div class="stat"><b style="color:var(--healthy)">${count('health', 'Healthy')}</b><span>healthy</span></div>
    <div class="stat"><b style="color:var(--progressing)">${count('health', 'Progressing')}</b><span>progressing</span></div>
    <div class="stat"><b style="color:var(--degraded)">${count('health', 'Degraded')}</b><span>degraded</span></div>
    <div class="stat"><b>${tot('controlPlane', 'ready') + tot('workers', 'ready')}</b><span>machines ready / ${tot('controlPlane', 'desired') + tot('workers', 'desired')}</span></div>`;

  const errs = Object.entries(state.mgmtErrors);
  $('#mgmtAlerts').innerHTML = errs.map(([m, e]) => `<div class="alert">Management cluster <a href="#/managements/${enc(m)}"><b>${esc(m)}</b></a> is not available: ${esc(e)}</div>`).join('');
  if (!all.length) {
    $('#tiles').innerHTML = `<div class="empty"><h3>No clusters</h3><p>There are no <code>Cluster</code> objects on the registered management clusters.</p><a class="btn primary" href="#/new">＋ Create a cluster</a> <a class="btn" href="#/managements">Management clusters</a></div>`;
    return;
  }
  if (!list.length) { $('#tiles').innerHTML = '<div class="empty"><h3>No results</h3><p>No cluster matches the filters.</p></div>'; return; }
  $('#tiles').innerHTML = `<div class="tiles">${list.map((c) => `
    <div class="tile h-${c.health}" data-m="${esc(c.management)}" data-ns="${esc(c.namespace)}" data-name="${esc(c.name)}">
      <div class="tile-head">${healthIcon(c.health)}<span class="name" title="${esc(c.name)}">${esc(c.name)}</span>${c.paused ? '<span class="tag">paused</span>' : ''}${c.deleting ? '<span class="tag">deleting</span>' : ''}</div>
      <dl class="kv">
        <dt>Management</dt><dd>${esc(c.management)} ${envTag(state.envs[c.management])}</dd>
        <dt>Namespace</dt><dd>${esc(c.namespace)}</dd>
        <dt>Health</dt><dd>${healthBadge(c.health)} <span class="muted">· ${esc(c.phase)}</span></dd>
        <dt>Version</dt><dd>${esc(c.version || '—')}${c.versions.length > 1 ? ` <span class="tag" title="${esc(c.versions.join(', '))}">mixed</span>` : ''}</dd>
        <dt>ClusterClass</dt><dd>${esc(c.clusterClass || '—')}</dd>
        <dt>Infra</dt><dd>${esc(c.infraKind || '—')}</dd>
        <dt>Control plane</dt><dd>${bar(c.controlPlane.ready, c.controlPlane.desired)}</dd>
        <dt>Workers</dt><dd>${bar(c.workers.ready, c.workers.desired)}</dd>
        <dt>Created</dt><dd>${age(c.created)} ago</dd>
      </dl>
      <div class="tile-actions">
        <a class="btn sm" data-need="admin" data-act="kc" href="${kubeconfigUrl(c)}" title="Download the kubeconfig">⬇ Kubeconfig</a>
        <button class="btn sm" data-need="operator" data-act="pause">${c.paused ? '▶ Resume' : '❚❚ Pause'}</button>
        <span class="spacer" style="flex:1"></span>
        <button class="btn sm danger" data-need="admin" data-act="del">Delete</button>
      </div>
    </div>`).join('')}</div>`;
  $$('.tile').forEach((el) => {
    const c = state.clusters.find((x) => x.management === el.dataset.m && x.namespace === el.dataset.ns && x.name === el.dataset.name);
    el.onclick = (e) => {
      const act = e.target.closest('[data-act]')?.dataset.act;
      if (act === 'kc') return e.stopPropagation();
      if (act === 'pause') return togglePause(c).catch((er) => toast(er.message, true));
      if (act === 'del') return confirmDelete(c);
      location.hash = clusterHref(c);
    };
  });
}

// ---------------- cluster detail ----------------
function renderDetail(mgmt, ns, name) {
  setNav('clusters');
  setCrumbs([{ label: 'Clusters', href: '#/clusters' }, { label: mgmt, href: `#/managements/${enc(mgmt)}` }, { label: ns }, { label: name }]);
  state.tree = null;
  state.mgmt = mgmt;
  $('#view').innerHTML = `
    <div class="toolbar" id="dToolbar"></div>
    <div id="dAlert"></div>
    <div class="summary" id="dSummary"><div class="loading">Loading…</div></div>
    <div class="tabs" id="dTabs">
      <button data-tab="tree">Resource tree</button>
      <button data-tab="troubleshoot">Troubleshoot</button>
      <button data-tab="nodes">Cluster nodes</button>
      <button data-tab="etcd">etcd</button>
      <button data-tab="metrics">Metrics</button>
      <button data-tab="conditions">Conditions</button>
      <button data-tab="maintenance">Maintenance</button>
      <button data-tab="addons">Add-ons</button>
      <button data-tab="backups">Backups</button>
      <button data-tab="history">History</button>
    </div>
    <div id="dContent"></div>`;
  $$('#dTabs button').forEach((b) => (b.onclick = () => { state.detailTab = b.dataset.tab; drawDetailTab(ns, name, true); }));
  state.refresh = () => loadTree(ns, name);
  loadTree(ns, name);
}

async function loadTree(ns, name) {
  try {
    state.tree = await api(`${mp(state.mgmt)}/clusters/${enc(ns)}/${enc(name)}/tree`);
    setLive(true);
  } catch (e) {
    setLive(false);
    if (/not found/i.test(e.message) && state.tree) { toast(`Cluster ${name} no longer exists`); location.hash = '#/clusters'; return; }
    $('#dSummary').innerHTML = `<div class="alert" style="margin:0">${esc(e.message)}</div>`;
    return;
  }
  const c = state.tree.cluster;
  $('#dToolbar').innerHTML = `
    <button class="btn" id="aRefresh">⟳ Refresh</button>
    <button class="btn" data-need="operator" id="aUpgrade">⇪ Upgrade</button>
    <button class="btn" data-need="operator" id="aPause">${c.paused ? '▶ Resume' : '❚❚ Pause'}</button>
    <a class="btn" data-need="admin" href="${kubeconfigUrl(c)}">⬇ Kubeconfig</a>
    <button class="btn" id="aYaml">Cluster YAML</button>
    <button class="btn" id="aShell" title="Run kubectl commands on this cluster">›_ kubectl</button>
    <span class="spacer"></span>
    <button class="btn danger" data-need="admin" id="aDelete">Delete</button>`;
  $('#aRefresh').onclick = () => loadTree(ns, name).then(() => toast('Refreshed'));
  $('#aUpgrade').onclick = () => openUpgrade(c);
  $('#aPause').onclick = () => togglePause(c).catch((e) => toast(e.message, true));
  $('#aDelete').onclick = () => confirmDelete(c);
  $('#aShell').onclick = () => openShell(c.management, { namespace: c.namespace, name: c.name });
  $('#aYaml').onclick = () => openPanel(state.tree.nodes.find((n) => n.kind === 'Cluster'), 'yaml');

  $('#dAlert').innerHTML = [
    c.paused ? '<div class="alert info">Reconciliation of this cluster is <b>paused</b> (spec.paused): CAPI makes no changes until it is resumed.</div>' : '',
    c.noCni ? `<div class="alert">No <b>network plugin (CNI)</b> in this cluster: its nodes stay NotReady and pods such as CoreDNS stay Pending.
      Install one ${'<button class="btn sm" data-need="admin" id="aCni">Install a CNI…</button>'} or apply its manifest with the cluster's kubeconfig.</div>` : '',
    c.certificatesDaysLeft != null && c.certificatesDaysLeft < 30 ? `<div class="alert">The control plane's certificates <b>${c.certificatesDaysLeft < 0 ? 'have expired' : `expire in ${c.certificatesDaysLeft} day${c.certificatesDaysLeft === 1 ? '' : 's'}`}</b> (${esc(new Date(c.certificatesExpiry).toLocaleDateString())}): renew them in the <b>Maintenance</b> tab.</div>` : '',
    c.cniInstalling ? `<div class="alert info">The network plugin <b>${esc(c.cniInstalling)}</b> is being installed by the Cluster API Add-on Provider for Helm:
      the nodes stay NotReady and CoreDNS Pending until it runs, usually a few minutes. Its progress: the HelmReleaseProxies in the tree.</div>` : '',
    c.message && c.health !== 'Progressing' ? `<div class="alert">${condMsg(c.message)}</div>` : '',
  ].join('');
  if ($('#aCni')) $('#aCni').onclick = () => openInstallCni(c);
  $('#dSummary').innerHTML = `
    <div><label>Health</label><div class="val">${healthBadge(c.health)}</div><div class="sub">Phase: ${esc(c.phase)}</div></div>
    <div><label>Version</label><div class="val">${esc(c.version || '—')}</div><div class="sub">${c.versions.length > 1 ? `Machines: ${esc(c.versions.join(', '))}` : '&nbsp;'}</div></div>
    <div><label>Control plane</label><div class="val">${bar(c.controlPlane.ready, c.controlPlane.desired)}</div><div class="sub">${esc(c.controlPlaneKind || '')}</div></div>
    <div><label>Workers</label><div class="val">${bar(c.workers.ready, c.workers.desired)}</div><div class="sub">&nbsp;</div></div>
    <div><label>Management cluster</label><div class="val"><a href="#/managements/${enc(c.management)}">${esc(c.management)}</a></div><div class="sub">${esc(c.namespace)}</div></div>
    <div><label>ClusterClass</label><div class="val">${esc(c.clusterClass || '—')}</div><div class="sub">${esc(c.infraKind || '')}</div></div>
    ${c.cni ? `<div><label>Network plugin</label><div class="val">${esc(c.cni.name)} ${esc(c.cni.version || '')}</div><div class="sub">${c.cni.upgradable
      ? '<button class="btn sm" data-need="admin" id="aCniUp">Upgrade…</button>' : 'Helm (shared proxy)'}</div></div>` : ''}
    <div><label>API endpoint</label><div class="val mono" title="${esc(c.endpoint || '')}">${esc(c.endpoint || '—')}</div><div class="sub">Created ${age(c.created)} ago</div></div>`;
  if ($('#aCniUp')) $('#aCniUp').onclick = () => openInstallCni(c);
  drawDetailTab(ns, name, !$('#dContent').hasChildNodes());
}

function drawDetailTab(ns, name, tabChanged) {
  $$('#dTabs button').forEach((b) => b.classList.toggle('active', b.dataset.tab === state.detailTab));
  if (!state.tree) return;
  if (state.detailTab === 'tree') drawTree();
  else if (state.detailTab === 'conditions') drawConditions(state.tree.cluster.conditions);
  else if (state.detailTab === 'nodes' && tabChanged) loadWorkload(ns, name);
  else if (state.detailTab === 'etcd' && tabChanged) loadWorkloadEtcd(ns, name);
  else if (state.detailTab === 'history' && tabChanged) loadHistory(state.tree.cluster.management, ns, name);
  else if (state.detailTab === 'troubleshoot' && tabChanged) loadTroubleshoot(state.tree.cluster.management, ns, name);
  else if (state.detailTab === 'maintenance') drawMaintenance();
  else if (state.detailTab === 'addons' && tabChanged) loadAddons(ns, name);
  else if (state.detailTab === 'backups' && tabChanged) loadBackups(ns, name);
  else if (state.detailTab === 'metrics' && tabChanged) { state.metricsHistory = []; loadMetrics(ns, name); }
}

// ---------------- metrics & capacity (through the workload cluster's kubeconfig; usage from its Metrics Server) ----------------
const fmtMilli = (m) => (m < 0 ? '—' : m >= 1000 ? `${+(m / 1000).toFixed(m >= 10000 ? 0 : 1)} CPU` : `${m}m`);
const fmtMem2 = (b) => (b < 0 ? '—' : b >= 1 << 30 ? `${(b / (1 << 30)).toFixed(1)} GiB` : `${Math.round(b / (1 << 20))} MiB`);
const pctOf = (a, b) => (a < 0 || !b ? null : Math.round((a * 100) / b));

// Meter: usage fill (severity), requests as a tick; the numbers stay in the text next to it.
function meter(used, req, total, fmt) {
  const u = pctOf(used, total), r = pctOf(req, total);
  const sev = (p) => (p == null ? '' : p >= 90 ? 'danger' : p >= 75 ? 'warn' : '');
  const main = u ?? r;
  return `<div class="meter-cell" title="${used >= 0 ? `Usage ${fmt(used)} (${u}%) · ` : ''}Requests ${fmt(req)} (${r}%) · Allocatable ${fmt(total)}">
    <div class="meter ${sev(main)}"><div class="fill ${u == null ? 'req-only' : ''}" style="width:${Math.min(main ?? 0, 100)}%"></div>${u != null && r != null ? `<div class="tick" style="left:${Math.min(r, 100)}%"></div>` : ''}</div>
    <div class="meter-txt">${u != null ? `<b>${u}%</b> used · ` : ''}${r ?? '—'}% requested <span class="muted">of ${fmt(total)}</span></div></div>`;
}

async function loadMetrics(ns, name) {
  clearTimeout(state.metricsTimer);
  const c = state.tree?.cluster;
  if (!c) return;
  if (!$('#metricsView')) $('#dContent').innerHTML = '<div id="metricsView"><div class="loading">Reading the nodes and the Metrics Server of the cluster…</div></div>';
  let m;
  try {
    m = await api(`${mp(c.management)}/clusters/${enc(ns)}/${enc(name)}/metrics`);
  } catch (e) {
    if (state.detailTab === 'metrics' && $('#metricsView')) $('#metricsView').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    state.metricsTimer = setTimeout(() => state.detailTab === 'metrics' && loadMetrics(ns, name), 30000);
    return;
  }
  if (state.detailTab !== 'metrics' || !$('#metricsView')) return;
  const t = m.total;
  if (m.usage) {
    state.metricsHistory.push({ t: Date.now(), cpu: pctOf(t.cpuUsage, t.cpu), mem: pctOf(t.memoryUsage, t.memory) });
    if (state.metricsHistory.length > 120) state.metricsHistory.shift();
  }
  $('#metricsView').innerHTML = `
    ${m.problems.length ? `<ul class="problems">${m.problems.map((p) => `<li>${esc(p)}</li>`).join('')}</ul>` : ''}
    ${m.message ? `<div class="alert info">${esc(m.message)}</div>` : ''}
    <div class="summary small">
      <div><label>CPU</label><div class="val">${m.usage ? `${pctOf(t.cpuUsage, t.cpu)}% used` : `${pctOf(t.cpuRequests, t.cpu)}% requested`}</div><div class="sub">${m.usage ? `${fmtMilli(t.cpuUsage)} of ` : `${fmtMilli(t.cpuRequests)} of `}${fmtMilli(t.cpu)} · ${pctOf(t.cpuRequests, t.cpu)}% requested</div></div>
      <div><label>Memory</label><div class="val">${m.usage ? `${pctOf(t.memoryUsage, t.memory)}% used` : `${pctOf(t.memoryRequests, t.memory)}% requested`}</div><div class="sub">${m.usage ? `${fmtMem2(t.memoryUsage)} of ` : `${fmtMem2(t.memoryRequests)} of `}${fmtMem2(t.memory)} · ${pctOf(t.memoryRequests, t.memory)}% requested</div></div>
      <div><label>Pods</label><div class="val">${t.pods}</div><div class="sub">of ${t.podCapacity} schedulable</div></div>
      <div><label>Nodes</label><div class="val">${bar(m.nodes.filter((n) => n.ready).length, m.nodes.length)}</div><div class="sub">checked ${age(m.checkedAt)} ago · every 15 s</div></div>
    </div>
    ${m.usage ? `<h3 class="section">Cluster usage <span class="muted" style="font-weight:normal">(since this tab was opened)</span></h3><div class="chart-card" id="mChart"></div>` : ''}
    <h3 class="section">Nodes</h3>
    <table class="grid"><thead><tr><th>Node</th><th>CPU</th><th>Memory</th><th>Pods</th></tr></thead><tbody>
      ${m.nodes.map((n) => `<tr><td><b>${esc(n.name)}</b><div class="muted">${esc(n.roles)}${n.ready ? '' : ' · <span class="bad">NotReady</span>'}${(n.pressure || []).map((p) => ` · <span class="bad">${esc(p)}</span>`).join('')}</div></td>
        <td style="width:30%">${meter(n.cpuUsage, n.cpuRequests, n.cpu, fmtMilli)}</td><td style="width:30%">${meter(n.memoryUsage, n.memoryRequests, n.memory, fmtMem2)}</td>
        <td>${n.pods} <span class="muted">/ ${n.podCapacity}</span></td></tr>`).join('')}
    </tbody></table>
    <div class="muted" style="margin:6px 0 0">Bar: usage (Metrics Server); tick: requests reserved by the pods' specs. The scheduler places pods on requests: a node whose requests are full takes no more pods, however idle it is.</div>
    <h3 class="section">Namespaces</h3>
    <table class="grid"><thead><tr><th>Namespace</th><th>Pods</th><th>CPU used</th><th>CPU requested</th><th>Memory used</th><th>Memory requested</th></tr></thead><tbody>
      ${m.namespaces.map((x) => `<tr><td><b>${esc(x.namespace)}</b></td><td>${x.pods}</td><td>${m.usage ? fmtMilli(x.cpuUsage) : '—'}</td><td>${fmtMilli(x.cpuRequests)}</td><td>${m.usage ? fmtMem2(x.memoryUsage) : '—'}</td><td>${fmtMem2(x.memoryRequests)}</td></tr>`).join('')}
    </tbody></table>
    <h3 class="section">Top pods</h3>
    <table class="grid"><thead><tr><th>Pod</th><th>Node</th><th>CPU used</th><th>CPU requested</th><th>Memory used</th><th>Memory requested</th></tr></thead><tbody>
      ${m.topPods.map((p) => `<tr><td><b>${esc(p.name)}</b><div class="muted">${esc(p.namespace)}</div></td><td>${esc(p.node || '—')}</td><td>${fmtMilli(p.cpuUsage)}</td><td>${fmtMilli(p.cpuRequests)}</td><td>${fmtMem2(p.memoryUsage)}</td><td>${fmtMem2(p.memoryRequests)}</td></tr>`).join('')}
    </tbody></table>`;
  if (m.usage) drawUsageChart($('#mChart'), state.metricsHistory);
  state.metricsTimer = setTimeout(() => state.detailTab === 'metrics' && loadMetrics(ns, name), 15000);
}

// Line chart of the cluster's CPU and memory usage (% of allocatable): one 0–100 % axis, two series, legend and
// end labels, crosshair tooltip.
function drawUsageChart(el, pts) {
  const W = el.clientWidth || 800, H = 200, L = 40, R = 110, T = 12, B = 24;
  const series = [{ key: 'cpu', label: 'CPU', cls: 's1' }, { key: 'mem', label: 'Memory', cls: 's2' }];
  const x = (i) => L + (pts.length < 2 ? (W - L - R) : (i * (W - L - R)) / (pts.length - 1));
  const y = (v) => T + (H - T - B) * (1 - v / 100);
  const grid = [0, 25, 50, 75, 100].map((v) => `<line class="grid" x1="${L}" x2="${W - R}" y1="${y(v)}" y2="${y(v)}"/><text class="axis" x="${L - 6}" y="${y(v) + 4}" text-anchor="end">${v}%</text>`).join('');
  const t0 = pts[0]?.t, tl = (tt) => new Date(tt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
  // End labels, kept 14 px apart when the two values are close.
  const last = pts[pts.length - 1] || {};
  const ly = series.map((s) => y(last[s.key] ?? 0));
  if (Math.abs(ly[0] - ly[1]) < 14) { const mid = (ly[0] + ly[1]) / 2, up = ly[0] <= ly[1] ? 0 : 1; ly[up] = mid - 7; ly[1 - up] = mid + 7; }
  const lines = series.map((s, k) => {
    const d = pts.map((p, i) => `${i ? 'L' : 'M'}${x(i).toFixed(1)},${y(p[s.key]).toFixed(1)}`).join('');
    return `<path class="line ${s.cls}" d="${d}"/>${pts.length === 1 ? `<circle class="dot ${s.cls}" cx="${x(0)}" cy="${y(last[s.key])}" r="4"/>` : ''}
      <text class="end" x="${W - R + 8}" y="${ly[k] + 4}">${s.label} ${last[s.key]}%</text>`;
  }).join('');
  el.innerHTML = `<div class="legend">${series.map((s) => `<span><i class="${s.cls}"></i>${s.label}</span>`).join('')}</div>
    <svg width="${W}" height="${H}" role="img" aria-label="CPU and memory usage of the cluster over time">${grid}
      ${t0 ? `<text class="axis" x="${L}" y="${H - 6}">${tl(t0)}</text><text class="axis" x="${W - R}" y="${H - 6}" text-anchor="end">${tl(pts[pts.length - 1].t)}</text>` : ''}
      ${lines}<line class="cross" id="mCross" y1="${T}" y2="${H - B}" hidden/><rect x="${L}" y="${T}" width="${W - L - R}" height="${H - T - B}" fill="transparent" id="mHit"/></svg>
    <div class="chart-tip" id="mTip" hidden></div>`;
  const hit = el.querySelector('#mHit'), cross = el.querySelector('#mCross'), tip = el.querySelector('#mTip');
  hit.onmousemove = (ev) => {
    const box = hit.getBoundingClientRect();
    const i = pts.length < 2 ? 0 : Math.round(((ev.clientX - box.left) / box.width) * (pts.length - 1));
    const p = pts[Math.max(0, Math.min(pts.length - 1, i))];
    cross.setAttribute('x1', x(i)); cross.setAttribute('x2', x(i)); cross.hidden = false;
    tip.hidden = false;
    tip.innerHTML = `<b>${tl(p.t)}</b>${series.map((s) => `<div><i class="${s.cls}"></i>${s.label} <b>${p[s.key]}%</b></div>`).join('')}`;
    tip.style.left = `${Math.min(x(i) + 12, W - 140)}px`;
  };
  hit.onmouseleave = () => { cross.hidden = true; tip.hidden = true; };
}

// ---------------- etcd backups ----------------
async function loadBackups(ns, name) {
  const c = state.tree?.cluster;
  if (!c) return;
  const base = `${mp(c.management)}/clusters/${enc(ns)}/${enc(name)}/backups`;
  if (!$('#backupsView')) $('#dContent').innerHTML = '<div id="backupsView"><div class="loading">Loading…</div></div>';
  let r;
  try { r = await api(base); } catch (e) {
    if (state.detailTab === 'backups') $('#dContent').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    return;
  }
  if (state.detailTab !== 'backups' || !$('#backupsView')) return;
  if (!r.configured) {
    $('#backupsView').innerHTML = `<div class="alert info">No storage for etcd snapshots on this hub. Set <code>BACKUP_S3_ENDPOINT</code>, <code>BACKUP_S3_BUCKET</code>, <code>BACKUP_S3_ACCESS_KEY</code>, <code>BACKUP_S3_SECRET_KEY</code> (any S3-compatible storage), or <code>BACKUP_DIR</code> (a PersistentVolume mounted in the hub): Secret <code>capi-dashboard-backup</code>, see <code>deploy/hub.yaml</code>.</div>`;
    return;
  }
  const p = r.policy || {};
  const intervals = [['', 'Off'], ['6h', 'Every 6 hours'], ['12h', 'Every 12 hours'], ['24h', 'Every day'], ['168h', 'Every week']];
  if (p.interval && !intervals.some(([v]) => v === p.interval)) intervals.push([p.interval, `Every ${p.interval}`]);
  $('#backupsView').innerHTML = `
    <div class="alert info" style="margin-bottom:12px">An etcd snapshot holds the whole state of the cluster, <b>Secrets included</b>: taking, downloading and deleting snapshots is for administrators, and every download is audited. Stored in <b>${esc(r.store)}</b>.</div>
    <div class="toolbar"><button class="btn primary" data-need="admin" id="bkNow">⤓ Take a snapshot now</button>
      <span class="spacer"></span>
      <label class="muted">Automatic</label><select id="bkEvery" data-need="admin">${intervals.map(([v, l]) => `<option value="${esc(v)}" ${v === (p.interval || '') ? 'selected' : ''}>${esc(l)}</option>`).join('')}</select>
      <label class="muted">keep</label><input type="number" id="bkKeep" min="1" max="365" value="${p.keep || 7}" style="width:70px" data-need="admin">
      <button class="btn" data-need="admin" id="bkSave">Save</button></div>
    ${r.error ? `<div class="alert">${esc(r.error)}</div>` : ''}
    ${r.backups.length ? `<table class="grid"><thead><tr><th>Snapshot</th><th>Taken</th><th>Size</th><th>Trigger</th><th></th></tr></thead><tbody>
      ${r.backups.map((b, i) => `<tr><td class="mono">${esc(b.name)}</td><td>${esc(fmtWhen(b.time))}<div class="muted">${age(b.time)} ago</div></td>
        <td>${esc(fmtBytes(b.size))}</td><td><span class="tag">${esc(b.trigger)}</span></td>
        <td style="white-space:nowrap"><a class="btn sm" data-need="admin" href="${base}/${enc(b.name)}" download>Download</a> <button class="btn sm" data-bkr="${i}">Restore…</button> <button class="btn sm danger" data-need="admin" data-bkd="${i}">Delete</button></td></tr>`).join('')}
    </tbody></table>` : '<div class="empty">No snapshot yet</div>'}`;
  $('#bkNow').onclick = async (ev) => {
    ev.target.disabled = true;
    ev.target.textContent = 'Taking the snapshot…';
    try { const x = await api(base, { method: 'POST' }); toast(x.message); } catch (e) { toast(e.message, true); }
    loadBackups(ns, name);
  };
  $('#bkSave').onclick = async () => {
    try { const x = await api(`${base}/policy`, { method: 'POST', body: { interval: $('#bkEvery').value, keep: Number($('#bkKeep').value) } }); toast(x.message); loadBackups(ns, name); } catch (e) { toast(e.message, true); }
  };
  $$('#backupsView [data-bkd]').forEach((b) => (b.onclick = () => {
    const x = r.backups[Number(b.dataset.bkd)];
    openModal(`Delete snapshot ${x.name}?`, '<div class="alert">It cannot be undone.</div>', [{ label: 'Cancel' }, { label: 'Delete', cls: 'danger solid', action: async () => {
      const res = await api(`${base}/${enc(x.name)}`, { method: 'DELETE' }); toast(res.message); loadBackups(ns, name);
    } }]);
  }));
  $$('#backupsView [data-bkr]').forEach((b) => (b.onclick = () => openRestore(c, r.backups[Number(b.dataset.bkr)])));
}

// Guided restore: restoring etcd rewrites the cluster's state and stops its API server, so the console does not run
// it; it gives the procedure for a kubeadm control plane (stacked etcd), with this snapshot's name.
function openRestore(c, b) {
  const file = `${c.name}-${b.name}`;
  const n = c.controlPlane?.desired || 1;
  const code = (s) => `<pre class="mono" style="background:var(--bg);border:1px solid var(--line);border-radius:var(--radius);padding:8px 10px;white-space:pre-wrap;font-size:12px">${esc(s)}</pre>`;
  openModal(`Restore ${c.name} from ${b.name}`, `
    <div class="alert">Restoring etcd brings the <b>whole cluster state</b> back to ${esc(fmtWhen(b.time))}: every object created since is lost, the API server is down during the restore. Use it when the cluster's data is lost or corrupted, not to undo one change.</div>
    <ol class="steps" style="padding-left:18px;line-height:1.5">
      <li><b>Pause the cluster</b> in the console (Pause), so that Cluster API does not replace machines during the restore.</li>
      <li>${n > 1 ? `The control plane has <b>${n}</b> machines: <b>scale it to 1</b> first, wait until one control-plane machine is left, and restore on it.` : 'One control-plane machine: restore on it.'}</li>
      <li>Download the snapshot, copy it to the control-plane node:${code(`scp ${file} <user>@<control-plane-node>:/var/tmp/snapshot.db`)}</li>
      <li>On the node, stop the API server and etcd (the kubelet stops static pods whose manifest is moved):${code(`sudo mkdir -p /etc/kubernetes/stopped
sudo mv /etc/kubernetes/manifests/kube-apiserver.yaml /etc/kubernetes/manifests/etcd.yaml /etc/kubernetes/stopped/
sudo crictl ps | grep -E "etcd|kube-apiserver"   # wait until empty`)}</li>
      <li>Restore the data directory (etcdutl ships in the etcd image):${code(`sudo mv /var/lib/etcd /var/lib/etcd.before-restore
ETCD_IMAGE=$(sudo grep "image:" /etc/kubernetes/stopped/etcd.yaml | awk '{print $2}')
sudo ctr -n k8s.io run --rm --mount type=bind,src=/var/tmp,dst=/var/tmp,options=rbind --mount type=bind,src=/var/lib,dst=/var/lib,options=rbind \\
  $ETCD_IMAGE etcd-restore etcdutl snapshot restore /var/tmp/snapshot.db \\
  --data-dir /var/lib/etcd --name $(hostname) \\
  --initial-cluster $(hostname)=https://<node-ip>:2380 --initial-advertise-peer-urls https://<node-ip>:2380`)}</li>
      <li>Start etcd and the API server again:${code(`sudo mv /etc/kubernetes/stopped/etcd.yaml /etc/kubernetes/manifests/
sleep 20
sudo mv /etc/kubernetes/stopped/kube-apiserver.yaml /etc/kubernetes/manifests/`)}</li>
      <li><b>Resume the cluster</b> in the console, then scale the control plane back to ${n}. Check the nodes and pods (tab <b>Cluster nodes</b>).</li>
    </ol>`, [{ label: 'Close' }, { label: 'Download the snapshot', cls: 'primary', action: () => { location.href = `${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/backups/${enc(b.name)}`; } }]);
}

// ---------------- add-ons: Helm charts of the catalog, installed by the Add-on Provider for Helm ----------------
const KIND_LABEL = { cni: 'Network plugin', addon: 'Add-on', other: 'HelmChartProxy' };
const RELEASE_HEALTH = { Healthy: 'Healthy', Degraded: 'Degraded', Progressing: 'Progressing' };

async function loadAddons(ns, name) {
  clearTimeout(state.addonsTimer);
  const c = state.tree?.cluster;
  if (!c) return;
  if (!$('#addonsView')) $('#dContent').innerHTML = '<div id="addonsView"><div class="loading">Loading…</div></div>';
  let list, catalog, cc;
  try {
    [list, cc] = await Promise.all([api(`${mp(c.management)}/clusters/${enc(ns)}/${enc(name)}/addons`), api(`${mp(c.management)}/clusterclasses`)]);
    state.addonCatalog ||= await api('/api/addons/catalog');
    state.addonCatalogInfo ||= await api('/api/addons/catalog/info');
    catalog = state.addonCatalog;
  } catch (e) {
    if (state.detailTab === 'addons') $('#dContent').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    return;
  }
  if (state.detailTab !== 'addons' || !$('#addonsView')) return;
  if (!cc.helmAddons) {
    $('#addonsView').innerHTML = `<div class="alert info">The Cluster API Add-on Provider for Helm is not installed on <b>${esc(c.management)}</b>: install it (<code>clusterctl init --addon helm</code>) to add charts to the clusters from here.</div>`;
    return;
  }
  const installed = new Map(list.filter((a) => a.kind === 'addon').map((a) => [a.name, a]));
  const info = state.addonCatalogInfo || {};
  $('#addonsView').innerHTML = `
    <h3 class="section" style="margin-top:0">Installed <span class="muted" style="font-weight:normal">(Helm releases of the Add-on Provider for Helm)</span></h3>
    ${list.length ? `<table class="grid"><thead><tr><th>Name</th><th>Kind</th><th>Version</th><th>Release</th><th>Status</th><th></th></tr></thead><tbody>
      ${list.map((a, i) => `<tr><td><b>${esc(a.displayName)}</b><div class="muted">chart ${esc(a.chart)}</div></td>
        <td><span class="tag">${esc(KIND_LABEL[a.kind] || a.kind)}</span></td>
        <td class="mono">${esc(a.version)}</td>
        <td>${esc(a.namespace)}/${esc(a.release)}${a.revision ? `<div class="muted">revision ${a.revision}</div>` : ''}</td>
        <td>${healthBadge(RELEASE_HEALTH[a.health] || 'Unknown', a.status)}${a.message ? `<div class="muted">${condMsg(a.message)}</div>` : ''}</td>
        <td style="white-space:nowrap">${a.kind === 'addon' && !a.deleting ? `<button class="btn sm" data-need="admin" data-up="${i}">Upgrade…</button> <button class="btn sm danger" data-need="admin" data-rm="${i}">Uninstall</button>`
          : a.kind === 'cni' ? '<span class="muted">see the CNI tile above</span>' : a.kind === 'other' ? '<span class="muted">managed outside the console</span>' : ''}</td></tr>`).join('')}
    </tbody></table>` : '<div class="empty">No Helm release in this cluster</div>'}
    <div style="display:flex;align-items:center;gap:8px;margin-top:22px">
      <h3 class="section" style="margin:0">Catalog</h3>
      <span class="muted">${info.custom ? `edited by ${esc(info.updatedBy || '?')} ${age(info.updatedAt)} ago` : 'built-in'}</span>
      <span style="flex:1"></span>
      ${info.custom ? '<button class="btn sm" data-need="hub" id="adReset" title="Go back to the built-in add-ons">Reset…</button>' : ''}
      <button class="btn sm primary" data-need="hub" id="adNew">＋ Add to the catalog</button>
    </div>
    <p class="muted" style="margin:4px 0 10px">Offered on every management cluster. Hub administrators add any chart of a Helm repository here; administrators of an environment install it in their clusters.</p>
    ${catalog.length ? `<div class="comp-grid">${catalog.map((a) => { const cur = installed.get(a.name); return `<div class="comp" style="--hc:var(${cur ? '--healthy' : '--unknown'})">
        <div class="comp-head"><b>${esc(a.displayName)}</b>${a.category ? `<span class="tag">${esc(a.category)}</span>` : ''}<span class="spacer" style="flex:1"></span>
          <span class="mono muted">${esc(a.versions?.[0] || '')}</span></div>
        <div class="comp-sub">${esc(a.description || '')}</div>
        <div class="comp-sub muted">chart <b>${esc(a.chartName)}</b> · namespace <b>${esc(a.namespace)}</b></div>
        <div style="margin-top:8px;display:flex;gap:6px;align-items:center;flex-wrap:wrap">${cur ? `<span class="tag">Installed · ${esc(cur.version)}</span>`
          : a.versions?.length ? `<button class="btn sm primary" data-need="admin" data-add="${esc(a.name)}">Install…</button>` : `<span class="muted">${esc(a.error || 'no version published')}</span>`}
          <span style="flex:1"></span>
          <button class="btn sm" data-need="hub" data-cedit="${esc(a.name)}">Edit…</button>
          <button class="btn sm danger" data-need="hub" data-cdel="${esc(a.name)}">Remove</button></div>
      </div>`; }).join('')}</div>` : '<div class="empty">The catalog is empty</div>'}`;
  const reload = () => { state.addonCatalog = null; state.addonCatalogInfo = null; loadAddons(ns, name); };
  $$('#addonsView [data-add]').forEach((b) => (b.onclick = () => openAddon(c, catalog.find((a) => a.name === b.dataset.add), null)));
  $('#adNew').onclick = () => openCatalogEntry(null, catalog, reload);
  $$('#addonsView [data-cedit]').forEach((b) => (b.onclick = () => openCatalogEntry(catalog.find((a) => a.name === b.dataset.cedit), catalog, reload)));
  $$('#addonsView [data-cdel]').forEach((b) => (b.onclick = () => {
    const a = catalog.find((x) => x.name === b.dataset.cdel);
    openModal(`Remove ${a.displayName} from the catalog?`, `<p>It is no longer offered on any management cluster.</p>
      <div class="alert info">Where it is installed it keeps running, and can still be uninstalled; to upgrade it, add it back with the same name (<code>${esc(a.name)}</code>).</div>`,
    [{ label: 'Cancel' }, { label: 'Remove', cls: 'danger solid', action: async () => {
      const r = await api(`/api/addons/catalog/${enc(a.name)}`, { method: 'DELETE' });
      toast(r.message);
      reload();
    } }]);
  }));
  if ($('#adReset')) $('#adReset').onclick = () => openModal('Reset the catalog?', `<p>The catalog goes back to the built-in add-ons: the entries added or edited here are lost. Installed releases are not touched.</p>`,
    [{ label: 'Cancel' }, { label: 'Reset', cls: 'danger solid', action: async () => {
      const r = await api('/api/addons/catalog/reset', { method: 'POST' });
      toast(r.message);
      reload();
    } }]);
  $$('#addonsView [data-up]').forEach((b) => (b.onclick = () => {
    const cur = list[Number(b.dataset.up)];
    const a = catalog.find((x) => x.name === cur.name);
    if (!a) { toast(`${cur.name} is no longer in the catalog`, true); return; }
    openAddon(c, a, cur);
  }));
  $$('#addonsView [data-rm]').forEach((b) => (b.onclick = () => {
    const cur = list[Number(b.dataset.rm)];
    openModal(`Uninstall ${cur.displayName} from ${c.name}?`, `<div class="alert">The Add-on Provider for Helm runs <code>helm uninstall ${esc(cur.release)}</code> in <b>${esc(c.namespace)}/${esc(c.name)}</b>: its workloads are deleted (custom resources and volumes may be lost).</div>`,
      [{ label: 'Cancel' }, { label: 'Uninstall', cls: 'danger solid', action: async () => {
        const r = await api(`${mp(c.management)}/clusters/${enc(ns)}/${enc(name)}/addons/${enc(cur.name)}`, { method: 'DELETE' });
        toast(r.message);
        loadAddons(ns, name);
      } }]);
  }));
  // While a release is being installed, upgraded or removed, refresh its state.
  if (list.some((a) => a.health !== 'Healthy')) state.addonsTimer = setTimeout(() => state.detailTab === 'addons' && loadAddons(ns, name), 8000);
}

// Adds (a null) or edits an entry of the catalog: any chart of a Helm repository (hub administrators). The hub
// reads the repository before saving: the chart must publish a stable version.
function openCatalogEntry(a, catalog, done) {
  const v = a || { name: '', displayName: '', category: '', description: '', repoURL: 'https://', chartName: '', namespace: '', releaseName: '', valuesTemplate: '' };
  const cats = [...new Set([...catalog.map((x) => x.category).filter(Boolean), 'Observability', 'Security', 'Networking', 'Storage', 'Delivery', 'Backup'])];
  openModal(a ? `Edit ${a.displayName}` : 'Add an add-on to the catalog', `
    <div class="field"><label>Helm repository URL</label><input id="ceRepo" value="${esc(v.repoURL)}" placeholder="https://prometheus-community.github.io/helm-charts" autocomplete="off" spellcheck="false">
      <div class="hint">The URL of <code>helm repo add</code> (it serves <code>index.yaml</code>). OCI registries are not supported.</div></div>
    <div style="display:grid;grid-template-columns:1fr 1fr;gap:0 12px">
      <div class="field"><label>Chart</label><input id="ceChart" value="${esc(v.chartName)}" placeholder="kube-prometheus-stack" autocomplete="off" spellcheck="false"></div>
      <div class="field"><label>Short name</label><input id="ceName" value="${esc(v.name)}" ${a ? 'disabled title="Used in the labels of its releases: it cannot change"' : ''} placeholder="prometheus" autocomplete="off" spellcheck="false">
        <div class="hint">lowercase, digits, dashes</div></div>
      <div class="field"><label>Display name</label><input id="ceDisplay" value="${esc(v.displayName)}" placeholder="Prometheus + Grafana" autocomplete="off"></div>
      <div class="field"><label>Category</label><input id="ceCat" value="${esc(v.category || '')}" list="ceCats" autocomplete="off"><datalist id="ceCats">${cats.map((x) => `<option value="${esc(x)}">`).join('')}</datalist></div>
      <div class="field"><label>Namespace of the release</label><input id="ceNs" value="${esc(v.namespace)}" placeholder="monitoring" autocomplete="off" spellcheck="false"></div>
      <div class="field"><label>Release name <span class="muted">(optional)</span></label><input id="ceRel" value="${esc(v.releaseName || '')}" placeholder="the short name" autocomplete="off" spellcheck="false"></div>
    </div>
    <div class="field"><label>Description</label><input id="ceDesc" value="${esc(v.description || '')}" maxlength="500" autocomplete="off"></div>
    <div class="field"><label>Default Helm values <span class="muted">(optional)</span></label><textarea id="ceValues" rows="7" class="mono" spellcheck="false" style="width:100%">${esc(v.valuesTemplate || '')}</textarea>
      <div class="hint">YAML proposed at installation (a Go template of the Add-on Provider for Helm: <code>{{ .Cluster.metadata.name }}</code>…). Releases already installed keep their values.</div></div>`,
  [{ label: 'Cancel' }, { label: a ? 'Save' : 'Add', cls: 'primary', action: async () => {
    const body = { name: $('#ceName').value.trim(), displayName: $('#ceDisplay').value.trim(), category: $('#ceCat').value.trim(), description: $('#ceDesc').value.trim(),
      repoURL: $('#ceRepo').value.trim(), chartName: $('#ceChart').value.trim(), namespace: $('#ceNs').value.trim(), releaseName: $('#ceRel').value.trim(), valuesTemplate: $('#ceValues').value };
    const r = await api(a ? `/api/addons/catalog/${enc(a.name)}` : '/api/addons/catalog', { method: a ? 'PUT' : 'POST', body });
    toast(r.message);
    done();
  } }]);
  // Suggestions from the chart name: short name, display name, namespace.
  if (!a) $('#ceChart').addEventListener('input', () => {
    const ch = $('#ceChart').value.trim().toLowerCase().replace(/[^a-z0-9-]/g, '-').slice(0, 32).replace(/^-+|-+$/g, '');
    for (const [id, val] of [['#ceName', ch], ['#ceNs', ch], ['#ceDisplay', $('#ceChart').value.trim()]]) {
      const el = $(id);
      if (!el.dataset.touched) el.value = val;
    }
  });
  ['#ceName', '#ceNs', '#ceDisplay'].forEach((id) => $(id).addEventListener('input', (e) => { if (e.isTrusted) e.target.dataset.touched = '1'; }));
}

// Install (cur null) or upgrade an add-on: version and Helm values (a Go template of CAAPH: {{ .Cluster.… }}).
function openAddon(c, a, cur) {
  const versions = cur ? a.versions.filter((v) => cmpVersion(v, cur.version) >= 0) : a.versions;
  openModal(`${cur ? 'Upgrade' : 'Install'} ${a.displayName} ${cur ? 'in' : 'into'} ${c.name}`, `
    <div class="field"><label>Version</label><select id="adVer">${versions.map((v) => `<option>${esc(v)}</option>`).join('')}</select>
      <div class="hint">${cur ? `Current: <b>${esc(cur.version)}</b>. helm upgrade in place; the same version applies new values only.` : `${esc(a.description || '')}`}</div></div>
    <div class="field"><label>Helm values</label><textarea id="adValues" rows="10" class="mono" spellcheck="false" style="width:100%">${esc(cur ? cur.values || '' : a.valuesTemplate || '')}</textarea>
      <div class="hint">YAML, rendered for this cluster by the Add-on Provider for Helm (Go template: <code>{{ .Cluster.metadata.name }}</code>, <code>{{ .Cluster.spec.clusterNetwork.pods.cidrBlocks }}</code>…). Empty: the catalog's values.</div></div>`,
  [{ label: 'Cancel' }, { label: cur ? 'Upgrade' : 'Install', cls: 'primary', action: async () => {
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/addons`, { method: 'POST', body: { name: a.name, version: $('#adVer').value, values: $('#adValues').value } });
    toast(r.message);
    loadAddons(c.namespace, c.name);
  } }]);
}

// ---------------- maintenance: automatic repair, certificates ----------------
function drawMaintenance() {
  const t = state.tree, c = t.cluster, cert = t.certificates || {};
  const base = `${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}`;
  const label = (a) => a.target === 'controlPlane' ? 'Control plane' : `MachineDeployment ${a.target}`;
  const days = cert.daysLeft;
  const certHealth = days == null ? 'Unknown' : days < 0 ? 'Degraded' : days < 30 ? 'Suspended' : 'Healthy';
  $('#dContent').innerHTML = `
    <h3 class="section" style="margin-top:0">Automatic repair <span class="muted" style="font-weight:normal">(MachineHealthCheck)</span></h3>
    <p class="muted">A machine whose node stays NotReady (checks of the ClusterClass, usually 5 minutes) is deleted and replaced. A control plane of one machine is never repaired automatically: etcd would be lost.</p>
    ${t.autoRepair?.length ? `<table class="grid"><thead><tr><th>Part</th><th>Automatic repair</th><th>Healthy machines</th><th>Repairs allowed now</th><th></th></tr></thead><tbody>
      ${t.autoRepair.map((a, i) => `<tr><td><b>${esc(label(a))}</b>${a.name ? `<div class="muted">${esc(a.name)}</div>` : ''}</td>
        <td>${healthBadge(a.enabled ? 'Healthy' : 'Suspended', a.enabled ? 'On' : 'Off')}</td>
        <td>${a.enabled ? bar(a.healthy, a.expected) : '—'}</td><td>${a.enabled ? a.remediationsAllowed : '—'}</td>
        <td>${a.changeable ? `<button class="btn sm" data-need="operator" data-ar="${i}">${a.enabled ? 'Disable' : 'Enable'}</button>` : '<span class="muted">no topology</span>'}</td></tr>`).join('')}
      </tbody></table>` : '<div class="empty">No MachineHealthCheck</div>'}
    <p class="muted">To replace one machine by hand: select it in the <b>Resource tree</b>, then <b>Replace machine</b>.</p>

    <h3 class="section">Certificates of the control plane</h3>
    <table class="grid"><tbody>
      <tr><td class="muted" style="width:220px">Expire</td><td>${cert.expiry ? `${healthBadge(certHealth, days < 0 ? 'Expired' : `in ${days} days`)} <span class="muted">${esc(new Date(cert.expiry).toLocaleString())}</span>` : '<span class="muted">unknown (no control-plane machine reports it)</span>'}</td></tr>
      <tr><td class="muted">Automatic renewal</td><td>${cert.renewable ? `<input type="number" id="certDays" min="0" max="300" style="width:80px" value="${cert.autoRenewDays || 0}"> days before expiry <span class="muted">(0: off; kubeadm needs 7 at least)</span>
        <button class="btn sm" data-need="operator" id="certAuto">Save</button>` : '<span class="muted">only with a KubeadmControlPlane</span>'}</td></tr>
      ${cert.rolloutAfter ? `<tr><td class="muted">Last renewal requested</td><td>${esc(new Date(cert.rolloutAfter).toLocaleString())} <span class="muted">(${age(cert.rolloutAfter)} ago)</span></td></tr>` : ''}
    </tbody></table>
    ${cert.renewable ? `<div class="toolbar" style="margin-top:10px"><button class="btn" data-need="operator" id="certRenew">↻ Renew now</button>
      <span class="muted">Rolls out the control plane: each control-plane machine is replaced by one with new certificates, one at a time${c.controlPlane.desired < 3 ? ' (with one machine, the API server is briefly unavailable)' : ''}.</span></div>` : ''}`;
  $('#dContent').insertAdjacentHTML('afterbegin', `<h3 class="section" style="margin-top:0">Scheduled operations</h3>
    <div class="toolbar"><span class="muted">Upgrades and scalings run by the hub in a maintenance window, once an administrator of the environment has approved them.</span>
      <span class="spacer"></span><button class="btn" data-need="operator" id="schedNew">🗓 Schedule…</button></div>
    <div id="schedList">${state.schedCache?.[c.namespace + '/' + c.name] || '<div class="loading">Loading…</div>'}</div>`);
  $('#dContent h3.section[style]:not(:first-child)')?.removeAttribute('style');
  $('#schedNew').onclick = () => openSchedule(c);
  loadScheduleList($('#schedList'), { management: c.management, namespace: c.namespace, cluster: c.name }, false);
  const post = async (path, body) => {
    try { const r = await api(`${base}/${path}`, { method: 'POST', body }); toast(r.message); loadTree(c.namespace, c.name); } catch (e) { toast(e.message, true); }
  };
  $$('#dContent [data-ar]').forEach((b) => (b.onclick = () => { const a = t.autoRepair[Number(b.dataset.ar)]; post('autorepair', { target: a.target, enabled: !a.enabled }); }));
  if ($('#certAuto')) $('#certAuto').onclick = () => post('certificates/auto-renew', { days: Number($('#certDays').value) });
  if ($('#certRenew')) $('#certRenew').onclick = () => openModal(`Renew the certificates of ${c.name}?`,
    `<div class="alert info">Every control-plane machine of <b>${esc(c.namespace)}/${esc(c.name)}</b> is replaced, one at a time, by a machine with new certificates (valid one year).</div>`,
    [{ label: 'Cancel' }, { label: 'Renew', cls: 'primary', action: () => post('certificates/renew', {}) }]);
}

// ---------------- audit journal ----------------
const RESULT_HEALTH = { ok: 'Healthy', error: 'Degraded', denied: 'Suspended' };

function auditTable(entries, withTarget) {
  if (!entries.length) return '<div class="empty">No entries</div>';
  return `<table class="grid"><thead><tr><th>When</th><th>User</th><th>Action</th>${withTarget ? '<th>On</th>' : ''}<th>Details</th><th>Result</th></tr></thead><tbody>
    ${entries.map((e) => {
      const target = e.cluster
        ? `<a href="#/m/${enc(e.management)}/clusters/${enc(e.namespace)}/${enc(e.cluster)}">${esc(e.namespace)}/${esc(e.cluster)}</a><div class="muted">${esc(e.management)}</div>`
        : e.management ? `<a href="#/managements/${enc(e.management)}">${esc(e.management)}</a>` : '<span class="muted">hub</span>';
      return `<tr>
        <td title="${esc(new Date(e.time).toLocaleString())}">${age(e.time)} ago<div class="muted">${esc(new Date(e.time).toLocaleString())}</div></td>
        <td><b>${esc(e.user)}</b><div class="muted">${esc([e.source, e.role].filter(Boolean).join(' · '))}${e.ip ? ` · ${esc(e.ip)}` : ''}</div></td>
        <td>${esc(e.action)}</td>
        ${withTarget ? `<td>${target}</td>` : ''}
        <td>${esc(e.details || '')}</td>
        <td>${healthBadge(RESULT_HEALTH[e.result] || 'Unknown', e.result)}${e.message ? `<div class="muted">${condMsg(e.message)}</div>` : ''}</td>
      </tr>`;
    }).join('')}</tbody></table>`;
}

// ---------------- Troubleshoot: known failures found in the cluster, with their cause and fix ----------------
const TS_SEV = { critical: 'Critical', warning: 'Warning', info: 'Info' };
function tsCommands(cmds, mgmt, cluster) {
  if (!cmds?.length) return '';
  return `<div class="ts-cmds">${cmds.map((c) => `<div class="ts-cmd"><code>${esc(c)}</code>
    <button type="button" class="btn sm" data-shcmd="${esc(c)}" title="Open the kubectl terminal with this command (edit it, then Enter)">›_</button></div>`).join('')}</div>`;
}
function tsBind(root, mgmt, cluster) {
  root.querySelectorAll('[data-shcmd]').forEach((b) => (b.onclick = () => shellPrefill(mgmt, cluster, b.dataset.shcmd)));
}
function shellPrefill(mgmt, cluster, cmd) {
  if (!sh.key || sh.mgmt !== mgmt || JSON.stringify(sh.cluster) !== JSON.stringify(cluster)) openShell(mgmt, cluster);
  else if (!$('#shellPanel').classList.contains('open')) openShell(mgmt, cluster);
  const inp = $('#shInput');
  inp.value = cmd;
  setTimeout(() => {
    inp.focus();
    const ph = cmd.indexOf('<'); // select the first placeholder to replace
    if (ph >= 0) inp.setSelectionRange(ph, cmd.indexOf('>', ph) + 1); else inp.setSelectionRange(cmd.length, cmd.length);
  }, 260);
}
function tsFinding(f, i) {
  const obj = (a) => `${esc(a.kind)} <b>${esc(a.namespace ? `${a.namespace}/${a.name}` : a.name)}</b>${a.node ? ` <span class="muted">on ${esc(a.node)}</span>` : ''}`;
  return `<div class="ts-card sev-${esc(f.severity)}">
    <div class="ts-head"><span class="ts-sev sev-${esc(f.severity)}">${TS_SEV[f.severity] || esc(f.severity)}</span>
      <span class="ts-title">${esc(f.title)}</span><span class="ts-cat">${esc(f.category)}</span>
      <span class="spacer"></span><span class="muted">${f.total} object${f.total > 1 ? 's' : ''}</span></div>
    <div class="ts-affected">${f.affected.map((a) => `<div>${obj(a)}<div class="ts-evidence">${esc(a.evidence)}</div></div>`).join('')}
      ${f.total > f.affected.length ? `<div class="muted">… and ${f.total - f.affected.length} more</div>` : ''}</div>
    <div class="ts-grid">
      <div><h4>Why</h4><p>${esc(f.cause)}</p></div>
      <div><h4>How to fix</h4><ol>${f.fix.map((x) => `<li>${esc(x)}</li>`).join('')}</ol></div>
    </div>
    ${f.commands?.length ? `<h4>Commands${f.affected[0] ? ` <span class="muted">(for ${esc(f.affected[0].name)})</span>` : ''}</h4>${tsCommands(f.commands)}` : ''}
  </div>`;
}
async function loadTroubleshoot(mgmt, ns, name) {
  $('#dContent').innerHTML = '<div class="loading">Reading the cluster: Cluster API objects, nodes, pods, events, services, volumes, network policies…</div>';
  try {
    const r = await api(`${mp(mgmt)}/clusters/${enc(ns)}/${enc(name)}/troubleshoot`);
    if (state.detailTab !== 'troubleshoot') return;
    const c = r.checked || {};
    const crit = r.findings.filter((f) => f.severity === 'critical').length, warn = r.findings.filter((f) => f.severity === 'warning').length;
    $('#dContent').innerHTML = `<div class="toolbar"><span class="muted">The console reads the cluster and recognises the known failures: for each one, why it happens and how to fix it.
      Checked: ${c.clusterApiObjects ?? 0} Cluster API objects with a problem · ${c.nodes ?? 0} nodes · ${c.pods ?? 0} pods · ${c.events ?? 0} warning events · ${c.services ?? 0} services · ${c.volumes ?? 0} volume claims · ${c.networkPolicies ?? 0} network policies.</span>
      <span class="spacer"></span><button class="btn sm" id="tsRefresh">⟳ Run again</button></div>
      ${r.errors?.length ? `<div class="alert">Not read: ${esc(r.errors.join(' · '))}</div>` : ''}
      ${r.findings.length ? `<div class="ts-summary"><b>${r.findings.length} problem${r.findings.length > 1 ? 's' : ''} found</b>${crit ? ` · <span class="sev-critical-t">${crit} critical</span>` : ''}${warn ? ` · <span class="sev-warning-t">${warn} warning${warn > 1 ? 's' : ''}</span>` : ''} · most severe first</div>
        ${r.findings.map(tsFinding).join('')}`
      : '<div class="ts-ok">✓ No known problem found. Nodes Ready, pods running, services with endpoints, volumes bound.</div>'}`;
    $('#tsRefresh').onclick = () => loadTroubleshoot(mgmt, ns, name);
    tsBind($('#dContent'), mgmt, { namespace: ns, name });
  } catch (e) {
    if (state.detailTab === 'troubleshoot') $('#dContent').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
  }
}

// ---------------- Node debug: a check run on a node (short-lived privileged pod, deleted afterwards) ----------------
function hintsHtml(list) {
  return (list || []).map((f, i) => `<details class="sh-hint sev-${esc(f.severity)}"${i === 0 ? ' open' : ''}><summary>💡 ${esc(f.title)}${f.affected[0]?.name ? ` · ${esc(f.affected[0].name)}` : ''}${f.total > 1 ? ` (+${f.total - 1})` : ''}</summary>
      <div>${esc(f.cause)}</div><ol>${f.fix.map((x) => `<li>${esc(x)}</li>`).join('')}</ol>
      ${f.commands.map((c) => `<div class="sh-hint-cmd" data-shcmd="${esc(c)}" title="Put it on the kubectl command line">$ ${esc(c)}</div>`).join('')}</details>`).join('');
}
let ndChecks = null;
async function openNodeDebug(mgmt, ns, name, node) {
  if (!ndChecks) ndChecks = await api(`${mp(mgmt)}/clusters/${enc(ns)}/${enc(name)}/nodedebug`);
  openModal(`Node debug · ${node}`, `
    <p class="muted nd-intro">Runs a check on the node, as <code>kubectl debug node</code>: a short-lived privileged pod (<code>${esc(ndChecks.image)}</code> in <code>${esc(ndChecks.namespace)}</code>) runs it in a chroot of the node, the console shows the output and deletes the pod. Admins only, audited.</p>
    <div class="nd-checks">${ndChecks.checks.map((c) => `<button type="button" class="nd-check" data-check="${esc(c.id)}" title="${esc(c.script)}"><b>${esc(c.title)}</b><span>${esc(c.help)}</span></button>`).join('')}</div>
    <form class="nd-custom" id="ndForm" autocomplete="off"><span class="sh-prompt">${esc(node)} #</span><input id="ndCmd" spellcheck="false" placeholder="or a command of your own, e.g. crictl logs --tail 50 <container id>"><button class="btn sm primary">Run</button></form>
    <div class="shbody nd-out" id="ndOut"><div class="sh-note"># Pick a check, or type a command.</div></div>`, [{ label: 'Close' }]);
  $('#modal .modal').classList.add('wide');
  const run = async (check, command) => {
    const out = $('#ndOut');
    const label = check === 'custom' ? command : ndChecks.checks.find((c) => c.id === check)?.script;
    out.insertAdjacentHTML('beforeend', `<div class="sh-cmd">${esc(node)} # ${esc(label)}</div>`);
    const box = document.createElement('div');
    box.innerHTML = '<div class="sh-note">creating the debug pod on the node, running…</div>';
    out.appendChild(box);
    out.scrollTop = out.scrollHeight;
    $$('#modalBody button').forEach((b) => (b.disabled = true));
    try {
      const { result: r, hints } = await api(`${mp(mgmt)}/clusters/${enc(ns)}/${enc(name)}/nodes/${enc(node)}/debug`, { method: 'POST', body: { check, command } });
      box.innerHTML = (r.stdout ? `<pre>${esc(r.stdout.replace(/\n$/, ''))}</pre>` : '') + (r.stderr ? `<div class="sh-err">${esc(r.stderr)}</div>` : '') +
        `<div class="sh-meta">${r.exitCode === 0 ? '✓' : `✗ exit ${r.exitCode}`} · ${(r.durationMs / 1000).toFixed(1)} s · pod ${esc(r.namespace)}/${esc(r.pod)} ${r.removed ? 'removed' : '<b>not removed: delete it</b>'}</div>` + hintsHtml(hints);
      box.querySelectorAll('[data-shcmd]').forEach((el) => (el.onclick = () => { closeModal(); shellPrefill(mgmt, { namespace: ns, name }, el.dataset.shcmd); }));
    } catch (e) {
      box.innerHTML = `<div class="sh-err">${esc(e.message)}</div>`;
    } finally {
      $$('#modalBody button').forEach((b) => (b.disabled = false));
      out.scrollTop = out.scrollHeight;
    }
  };
  $$('#modalBody [data-check]').forEach((b) => (b.onclick = () => run(b.dataset.check)));
  $('#ndForm').onsubmit = (ev) => { ev.preventDefault(); const c = $('#ndCmd').value.trim(); if (c) run('custom', c); };
}

async function loadHistory(mgmt, ns, name) {
  $('#dContent').innerHTML = '<div class="loading">Loading…</div>';
  try {
    const r = await api(`/api/audit?management=${enc(mgmt)}&namespace=${enc(ns)}&cluster=${enc(name)}&limit=200`);
    if (state.detailTab !== 'history') return;
    $('#dContent').innerHTML = `<div class="toolbar"><span class="muted">Changes made to this cluster through the console${r.persisted ? '' : ' (journal kept in memory only: lost when the hub restarts)'}.</span>
      <span class="spacer"></span><button class="btn sm" id="hRefresh">⟳ Refresh</button></div>${auditTable(r.entries, false)}`;
    $('#hRefresh').onclick = () => loadHistory(mgmt, ns, name);
  } catch (e) {
    $('#dContent').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
  }
}

function renderAudit() {
  setNav('audit');
  setCrumbs([{ label: 'Audit journal' }]);
  closePanel();
  $('#view').innerHTML = `
    <div id="notifyInfo"></div>
    <div class="toolbar">
      <input id="aUser" placeholder="User" style="width:200px" autocomplete="off">
      <input id="aCluster" placeholder="Cluster" style="width:180px" autocomplete="off">
      <select id="aResult"><option value="">All results</option><option value="ok">ok</option><option value="error">error</option><option value="denied">denied</option></select>
      <span class="spacer"></span><span class="muted" id="aInfo"></span><button class="btn" id="aRefresh">⟳ Refresh</button>
    </div>
    <div id="auditList"><div class="loading">Loading…</div></div>`;
  const load = async () => {
    try {
      const r = await api(`/api/audit?user=${enc($('#aUser').value.trim())}&cluster=${enc($('#aCluster').value.trim())}&limit=1000`);
      const res = $('#aResult').value;
      const list = res ? r.entries.filter((e) => e.result === res) : r.entries;
      $('#aInfo').textContent = `${list.length} entr${list.length === 1 ? 'y' : 'ies'}${r.persisted ? '' : ' · kept in memory only'}`;
      $('#auditList').innerHTML = auditTable(list, true);
    } catch (e) {
      $('#auditList').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    }
  };
  let t;
  for (const id of ['#aUser', '#aCluster']) $(id).addEventListener('input', () => { clearTimeout(t); t = setTimeout(load, 300); });
  $('#aResult').onchange = load;
  $('#aRefresh').onclick = load;
  state.refresh = load;
  load();
  if (state.info.user?.hubAdmin) loadNotifications();
}

// Provider updates of a management cluster: installed versions, newest releases (GitHub), clusterctl commands.
const PROV_STATUS = {
  'up-to-date': ['Healthy', 'Up to date'],
  patch: ['Progressing', 'Patch available'],
  minor: ['Progressing', 'New version'],
  unknown: ['Unknown', 'Unknown'],
};
async function loadProviderUpdates(name) {
  let u;
  try {
    u = await api(`${mp(name)}/providers/updates`);
  } catch (e) {
    if ($('#provUpdates')) $('#provUpdates').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    return;
  }
  if (!$('#provUpdates')) return;
  const block = (title, cmd, id) => `<h3 class="section">${title}</h3>
    <div style="position:relative"><pre class="mono" style="background:var(--bg);border:1px solid var(--line);border-radius:var(--radius);padding:10px 12px;white-space:pre-wrap">${esc(cmd)}</pre>
    <button class="btn sm" data-copy="${id}" style="position:absolute;top:6px;right:6px">Copy</button></div>`;
  const cmds = { plan: u.planCommand, all: u.command, patch: u.patchCommand };
  $('#provUpdates').innerHTML = `
    <table class="grid"><thead><tr><th>Provider</th><th>Type</th><th>Namespace</th><th>Installed</th><th>Latest patch</th><th>Latest release</th><th>Status</th></tr></thead><tbody>
    ${u.providers.map((p) => {
      const [h, label] = PROV_STATUS[p.status] || PROV_STATUS.unknown;
      const repo = p.repo ? `<div class="muted"><a href="https://github.com/${esc(p.repo)}/releases" target="_blank" rel="noopener">${esc(p.repo)}</a></div>` : '';
      return `<tr><td><b>${esc(p.provider)}</b>${repo}</td><td>${esc(TYPE_LABEL[p.type] || p.type)}</td><td>${esc(p.namespace)}</td><td class="mono">${esc(p.version)}</td>
        <td class="mono">${esc(p.latestPatch || '—')}</td><td class="mono">${esc(p.latest || '—')}</td>
        <td>${healthBadge(h, label)}${p.error ? `<div class="muted">${esc(p.error)}</div>` : ''}</td></tr>`;
    }).join('')}</tbody></table>
    <div class="alert info" style="margin-top:14px">The console does not upgrade the providers itself: <code>clusterctl</code> replaces their CRDs, webhooks and RBAC, rights its ServiceAccount on the management cluster does not have. Run the command with a kubeconfig of <b>${esc(name)}</b> (an administrator's), and a <code>clusterctl</code> at least as recent as the target version of Cluster API. <code>clusterctl upgrade plan</code> checks the API contract of each provider first; read the release notes of a new minor version before applying it. The workload clusters keep running during the upgrade.</div>
    ${u.patchCommand ? block('Patch releases only (same minor versions, safest)', u.patchCommand, 'patch') : ''}
    ${u.command ? block('Upgrade to the latest releases', u.command, 'all') : '<div class="empty">Every known provider is up to date.</div>'}
    ${block('Check first', u.planCommand, 'plan')}
    <div class="muted">Releases checked ${age(u.checkedAt)} ago (cached one hour).</div>`;
  $$('[data-copy]').forEach((b) => (b.onclick = () => navigator.clipboard.writeText(cmds[b.dataset.copy]).then(() => toast('Command copied'))));
}

// ---------------- scheduled operations ----------------
const SCHED_HEALTH = { pending: 'Suspended', approved: 'Progressing', running: 'Progressing', done: 'Healthy', failed: 'Degraded', rejected: 'Unknown', cancelled: 'Unknown', expired: 'Degraded' };
const fmtWhen = (t) => new Date(t).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' });
const describeOp = (o) => (o.kind === 'upgrade' ? `Upgrade ${o.from ? `${esc(o.from)} → ` : 'to '}<b>${esc(o.version)}</b>`
  : `Scale ${o.target?.kind === 'MachineDeployment' ? `MachineDeployment <b>${esc(o.target.name)}</b>` : '<b>control plane</b>'} to <b>${o.replicas}</b>`);

async function loadScheduleList(el, filter, withCluster) {
  try {
    const q = new URLSearchParams(filter || {}).toString();
    const r = await api(`/api/schedule${q ? `?${q}` : ''}`);
    if (!el.isConnected) return;
    const ops = r.operations;
    const remember = () => { if (filter?.cluster) (state.schedCache ||= {})[`${filter.namespace}/${filter.cluster}`] = el.innerHTML; };
    if (!ops.length) { el.innerHTML = `<div class="empty">No scheduled operation${r.persisted ? '' : ' (kept in memory only)'}</div>`; remember(); return; }
    el.innerHTML = `<table class="grid"><thead><tr><th>Operation</th>${withCluster ? '<th>Cluster</th>' : ''}<th>Window</th><th>Requested</th><th>Status</th><th></th></tr></thead><tbody>
      ${ops.map((o, i) => `<tr><td>${describeOp(o)}${o.note ? `<div class="muted">${esc(o.note)}</div>` : ''}</td>
        ${withCluster ? `<td><a href="#/m/${enc(o.management)}/clusters/${enc(o.namespace)}/${enc(o.cluster)}">${esc(o.namespace)}/${esc(o.cluster)}</a><div class="muted">${esc(o.management)}</div></td>` : ''}
        <td>${esc(fmtWhen(o.start))}<div class="muted">until ${esc(fmtWhen(o.end))}</div></td>
        <td><b>${esc(o.requestedBy)}</b><div class="muted">${age(o.requestedAt)} ago${o.approvedBy ? ` · approved by ${esc(o.approvedBy)}` : ''}</div></td>
        <td>${healthBadge(SCHED_HEALTH[o.status] || 'Unknown', o.status)}${o.message ? `<div class="muted">${condMsg(o.message)}</div>` : ''}</td>
        <td style="white-space:nowrap">${o.canApprove ? `<button class="btn sm primary" data-sa="${i}">Approve</button> <button class="btn sm danger" data-sr="${i}">Reject</button> ` : ''}${o.canCancel ? `<button class="btn sm" data-sc="${i}">Cancel</button>` : ''}</td></tr>`).join('')}
    </tbody></table>`;
    remember();
    const act = async (o, verb, body) => {
      try { const res = await api(`/api/schedule/${enc(o.id)}/${verb}`, { method: 'POST', body }); toast(res.message || verb); loadScheduleList(el, filter, withCluster); refreshSchedBadge(); } catch (e) { toast(e.message, true); }
    };
    $$('[data-sa]', el).forEach((b) => (b.onclick = () => act(ops[Number(b.dataset.sa)], 'approve')));
    $$('[data-sc]', el).forEach((b) => (b.onclick = () => act(ops[Number(b.dataset.sc)], 'cancel')));
    $$('[data-sr]', el).forEach((b) => (b.onclick = () => {
      const o = ops[Number(b.dataset.sr)];
      openModal('Reject the operation?', `<div class="field"><label>Reason (optional)</label><input id="srReason" autocomplete="off" maxlength="300"></div>`,
        [{ label: 'Cancel' }, { label: 'Reject', cls: 'danger solid', action: () => act(o, 'reject', { reason: $('#srReason').value.trim() }) }]);
    }));
  } catch (e) {
    el.innerHTML = `<div class="alert">${esc(e.message)}</div>`;
  }
}

function renderSchedule() {
  setNav('schedule');
  setCrumbs([{ label: 'Scheduled operations' }]);
  closePanel();
  $('#view').innerHTML = `<div class="toolbar"><span class="muted">Upgrades and scalings run by the hub in their maintenance window, once approved by an administrator of the environment (an administrator's own requests are approved at once; a request is approved by someone else than its requester). Schedule one from the <b>Maintenance</b> tab of a cluster.</span>
    <span class="spacer"></span><button class="btn" id="sRefresh">⟳ Refresh</button></div><div id="schedAll"><div class="loading">Loading…</div></div>`;
  const load = () => loadScheduleList($('#schedAll'), null, true);
  $('#sRefresh').onclick = load;
  state.refresh = load;
  load();
}

// Badge of the Schedule link: operations waiting for the user's approval.
async function refreshSchedBadge() {
  try {
    const r = await api('/api/schedule');
    const n = r.operations.filter((o) => o.canApprove).length;
    $('#navSchedBadge').hidden = !n;
    $('#navSchedBadge').textContent = n;
    $('#navSchedBadge').title = `${n} operation(s) waiting for your approval`;
  } catch { /* signed out */ }
}
setTimeout(refreshSchedBadge, 1500);
setInterval(() => document.visibilityState === 'visible' && refreshSchedBadge(), 60000);

async function openSchedule(c) {
  const vl = await kubeVersions(c.infraKind);
  const targets = state.tree.nodes.filter((n) => n.scalable && (n.kind === 'MachineDeployment' || n.kind.endsWith('ControlPlane')));
  const pad = (n) => String(n).padStart(2, '0');
  const local = (d) => `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
  const tomorrow = new Date(); tomorrow.setDate(tomorrow.getDate() + 1); tomorrow.setHours(2, 0, 0, 0);
  openModal(`Schedule an operation on ${c.name}`, `
    <div class="form">
      <div class="field"><label>Operation</label><select id="sKind"><option value="upgrade">Upgrade Kubernetes</option>${targets.length ? '<option value="scale">Scale</option>' : ''}</select></div>
      <div class="field" id="sUp"><label>New version</label><input id="sVersion" value="${esc(suggestUpgrade(vl.versions, c.version, vl.strict))}" autocomplete="off">
        <div class="hint">Current: <b>${esc(c.version || '?')}</b>. One minor version at a time.</div></div>
      <div class="field" id="sSc" hidden><label>Part</label><select id="sTarget">${targets.map((n, i) => `<option value="${i}">${n.kind === 'MachineDeployment' ? `MachineDeployment ${esc(n.name)}` : `Control plane (${esc(n.kind)})`} · now ${esc((n.info.match(/\/(\d+)/) || [])[1] ?? '?')}</option>`).join('')}</select>
        <label style="margin-top:8px">Replicas</label><input type="number" id="sReplicas" min="0" value="1"></div>
      <div class="field"><label>Window start</label><input type="datetime-local" id="sStart" value="${local(tomorrow)}">
        <div class="hint">Your local time (${esc(Intl.DateTimeFormat().resolvedOptions().timeZone)}). The hub starts as soon as the window opens and the cluster is Healthy.</div></div>
      <div class="field"><label>Window length</label><select id="sLen"><option value="1">1 hour</option><option value="2">2 hours</option><option value="4" selected>4 hours</option><option value="8">8 hours</option><option value="24">1 day</option><option value="72">3 days</option></select>
        <div class="hint">Not started by the end of the window (not approved, cluster not Healthy): the operation expires.</div></div>
      <div class="field"><label>Note</label><input id="sNote" maxlength="500" placeholder="Reason, change ticket…" autocomplete="off"></div>
    </div>
    <div class="alert" id="sWarn" hidden></div>${overrideHtml('sOverride')}`,
  [{ label: 'Cancel' }, { label: 'Schedule', cls: 'primary', action: async () => {
    const kind = $('#sKind').value;
    if (kind === 'upgrade') check();
    const start = new Date($('#sStart').value);
    if (isNaN(start)) throw new Error('Choose the start of the window');
    const end = new Date(start.getTime() + Number($('#sLen').value) * 3600e3);
    const t = targets[Number($('#sTarget').value)];
    const body = { kind, start: start.toISOString(), end: end.toISOString(), note: $('#sNote').value.trim() };
    if (kind === 'upgrade') body.version = $('#sVersion').value.trim();
    else Object.assign(body, { target: { apiVersion: t.apiVersion, kind: t.kind, name: t.name }, replicas: Number($('#sReplicas').value) });
    const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/schedule`, { method: 'POST', body });
    toast(r.message);
    if (state.detailTab === 'maintenance') drawMaintenance();
    refreshSchedBadge();
  } }]);
  const check = wireVersion($('#sVersion'), vl, $('#sWarn'), $('#sOverride'), c.version);
  $('#sKind').onchange = () => { const up = $('#sKind').value === 'upgrade'; $('#sUp').hidden = !up; $('#sSc').hidden = up; $('#sWarn').hidden = !up || $('#sWarn').hidden; };
}

// Notifications (hub administrators): where they go, which events, the last delivery of each destination.
async function loadNotifications() {
  try {
    const n = await api('/api/notifications');
    if (!$('#notifyInfo')) return;
    if (!n.enabled) {
      $('#notifyInfo').innerHTML = `<div class="alert info">Notifications are off. Set <code>NOTIFY_SLACK_WEBHOOK_URL</code>, <code>NOTIFY_TEAMS_WEBHOOK_URL</code> or <code>NOTIFY_WEBHOOK_URL</code> (Secret <code>capi-dashboard-notify</code>) to be told when a cluster turns Degraded, a management cluster is unreachable or certificates are about to expire.</div>`;
      return;
    }
    const last = (n.last || []).map((d) => `${esc(d.sink)}: ${d.error ? `<b style="color:#9b2f39">${esc(d.error)}</b>` : 'delivered'} ${age(d.time)} ago`).join(' · ');
    $('#notifyInfo').innerHTML = `<div class="alert info" style="display:flex;gap:12px;align-items:center">
      <div style="flex:1">🔔 Notifications to <b>${n.sinks.map(esc).join(', ')}</b> for <b>${n.categories.map(esc).join(', ')}</b>${last ? `<div class="muted">${last}</div>` : ''}</div>
      <button class="btn sm" data-need="hub" id="nTest">Send a test</button></div>`;
    $('#nTest').onclick = async () => {
      try {
        await api('/api/notifications/test', { method: 'POST' });
        toast('Test notification sent');
        setTimeout(loadNotifications, 3000);
      } catch (e) { toast(e.message, true); }
    };
  } catch (e) { /* not a hub administrator */ }
}

// etcd of the workload cluster: leader, members, quorum, database (etcdctl in its etcd pods, via its kubeconfig).
async function loadWorkloadEtcd(ns, name) {
  $('#dContent').innerHTML = '<div class="loading">Querying etcd in the workload cluster…</div>';
  try {
    const e = await api(`${mp(state.mgmt)}/clusters/${enc(ns)}/${enc(name)}/etcd`);
    if (state.detailTab !== 'etcd') return;
    $('#dContent').innerHTML = `
      <div class="toolbar"><span class="muted">Checked ${age(e.checkedAt)} ago</span><span class="spacer"></span><button class="btn sm" id="eRefresh">⟳ Refresh</button></div>
      ${(e.problems || []).length ? `<ul class="problems">${e.problems.map((p) => `<li>${esc(p)}</li>`).join('')}</ul>` : ''}
      ${etcdSection(e, true)}`;
    $('#eRefresh').onclick = () => loadWorkloadEtcd(ns, name);
    wireWorkloadLogs(ns, name);
  } catch (err) {
    if (state.detailTab !== 'etcd') return;
    $('#dContent').innerHTML = `<div class="alert">Cannot query etcd: ${esc(err.message)}</div>`;
  }
}

function drawConditions(conds) {
  $('#dContent').innerHTML = conds.length ? `<table class="grid"><thead><tr><th>Type</th><th>Status</th><th>Reason</th><th>Message</th><th>Since</th></tr></thead><tbody>
    ${conds.map((c) => `<tr><td><b>${esc(c.type)}</b></td><td>${condStatus(c)}</td><td>${esc(c.reason || '')}</td><td>${condMsg(c.message)}</td><td class="muted">${age(c.lastTransitionTime)}</td></tr>`).join('')}
    </tbody></table>` : '<div class="empty">No conditions</div>';
}
// v1beta2 conditions of negative polarity: False is the normal state ("not scaling", "not paused"…), True an
// operation in progress (or a pause). The same list as ignoredConds in internal/health.
const NEGATIVE_CONDS = /^(Paused|Deleting|RollingOut|ScalingUp|ScalingDown|Remediating|Updating|Provisioning)$/;
function condStatus(c) {
  let h;
  if (NEGATIVE_CONDS.test(c.type)) {
    h = c.status === 'False' ? 'Healthy' : c.status === 'True' ? (c.type === 'Paused' ? 'Suspended' : 'Progressing') : 'Unknown';
  } else if (c.status === 'True') {
    h = /Failed$/.test(c.type) ? 'Degraded' : 'Healthy';
  } else if (c.status === 'False') {
    // Machines not up to date yet: a rollout in progress, not a failure.
    h = c.severity === 'Info' || /UpToDate$/.test(c.type) ? 'Progressing' : 'Degraded';
  } else {
    h = 'Unknown';
  }
  return `<span class="health h-${h}">${healthIcon(h)}${esc(c.status)}</span>`;
}

// Logs buttons of the pods of a workload cluster (Cluster nodes and etcd tabs): the shared log viewer.
function wireWorkloadLogs(ns, name) {
  $$('#dContent [data-logs]').forEach((b) => (b.onclick = () => { const [pns, pod] = b.dataset.logs.split('|'); openLogs(state.mgmt, pns, pod, { namespace: ns, name }); }));
}

async function loadWorkload(ns, name) {
  $('#dContent').innerHTML = '<div class="loading">Connecting to the workload cluster…</div>';
  try {
    const w = await api(`${mp(state.mgmt)}/clusters/${enc(ns)}/${enc(name)}/workload`);
    if (state.detailTab !== 'nodes') return;
    const bad = w.pods.filter((p) => !['Running', 'Succeeded'].includes(p.phase));
    $('#dContent').innerHTML = `
      <div class="toolbar"><span class="muted">API server: <code>${esc(w.server)}</code></span><span class="spacer"></span><button class="btn sm" id="wRefresh">⟳ Refresh</button></div>
      <table class="grid"><thead><tr><th>Node</th><th>Status</th><th>Roles</th><th>Version</th><th>Internal IP</th><th>CPU / Memory</th><th>OS / Runtime</th><th>Age</th><th></th></tr></thead><tbody>
      ${w.nodes.map((n) => `<tr><td><b>${esc(n.name)}</b></td><td>${healthBadge(n.ready ? 'Healthy' : 'Degraded')}</td><td>${esc(n.roles)}</td><td>${esc(n.version)}</td><td class="mono">${esc(n.ip || '')}</td><td title="${esc(`${n.cpu} CPU, ${n.memory}`)}">${esc(fmtCpu(n.cpu))} · ${esc(fmtMem(n.memory))}</td><td class="muted">${esc(n.os)}<br>${esc(n.runtime)}</td><td>${age(n.created)}</td>
        <td><button class="btn sm" data-need="admin" data-nd="${esc(n.name)}" title="Run checks on this node: crictl, journalctl, disk, memory, network…">🩺 Node debug</button></td></tr>`).join('')}
      </tbody></table>
      <h3 class="section">Pods (${w.pods.length}${bad.length ? `, <span style="color:var(--degraded)">${bad.length} not Running</span>` : ''})</h3>
      <table class="grid"><thead><tr><th>Namespace</th><th>Pod</th><th>Phase</th><th>Ready</th><th>Restarts</th><th>Node</th><th></th></tr></thead><tbody>
      ${[...bad, ...w.pods.filter((p) => !bad.includes(p))].slice(0, 300).map((p) => `<tr><td>${esc(p.namespace)}</td><td>${esc(p.name)}</td><td>${healthBadge(p.phase === 'Running' || p.phase === 'Succeeded' ? 'Healthy' : p.phase === 'Pending' ? 'Progressing' : 'Degraded')} <span class="muted">${esc(p.phase)}</span></td><td>${esc(p.ready)}</td><td>${p.restarts}</td><td class="muted">${esc(p.node || '')}</td>
        <td>${p.phase === 'Pending' && p.ready.startsWith('0/') && !p.node ? '' : p.namespace === 'kube-system' ? logsBtn(p.namespace, p.name) : logsBtn(p.namespace, p.name).replace('<button', '<button data-need="operator"')}</td></tr>`).join('')}
      </tbody></table>`;
    $('#wRefresh').onclick = () => loadWorkload(ns, name);
    $$('#dContent [data-nd]').forEach((b) => (b.onclick = () => openNodeDebug(state.mgmt, ns, name, b.dataset.nd).catch((e) => toast(e.message, true))));
    wireWorkloadLogs(ns, name);
  } catch (e) {
    $('#dContent').innerHTML = `<div class="alert">Cannot reach the workload cluster: ${esc(e.message)}</div>
      <div class="alert info">The kubeconfig is read from the <code>${esc(name)}-kubeconfig</code> secret. With CAPD (Docker), the API address is often unreachable from macOS; this is expected until the cluster is exposed.</div>`;
  }
}

// --- Argo CD-style tree ---
const NODE_W = 250, NODE_H = 58, COL_W = 310, ROW_H = 76, PAD = 24;
const KIND_RANK = (k) => (/Cluster$/.test(k) && k !== 'Cluster' ? 0 : /ControlPlane$/.test(k) ? 1 : /MachineTemplate$/.test(k) ? 2 : /ConfigTemplate$/.test(k) ? 3
  : k === 'MachineDeployment' ? 4 : k === 'MachinePool' ? 5 : k === 'MachineHealthCheck' ? 6 : k === 'MachineSet' ? 7 : k === 'Machine' ? 8 : 9);

function drawTree() {
  const content = $('#dContent');
  let wrap = $('#treeWrap');
  if (!wrap) {
    content.innerHTML = `<div class="tree-wrap" id="treeWrap">
      <div class="tree-legend">
        <label><input type="checkbox" id="showInfra" ${state.showInfra ? 'checked' : ''}> Show infra & bootstrap</label>
        <input class="search" id="treeSearch" placeholder="Filter by name…" style="min-width:200px;padding:4px 9px">
        <span class="spacer" style="flex:1"></span>
        <span>Click a resource to see its details, YAML and events.</span>
      </div><div class="tree" id="tree"></div></div>`;
    $('#showInfra').onchange = (e) => { state.showInfra = e.target.checked; localStorage.setItem('capi.showInfra', state.showInfra ? '1' : '0'); drawTree(); };
    $('#treeSearch').oninput = () => drawTree();
    wrap = $('#treeWrap');
  }
  const q = $('#treeSearch').value.trim().toLowerCase();
  const nodes = state.tree.nodes.filter((n) => state.showInfra || !isInfraOrBootstrap(n));
  const byId = new Map(nodes.map((n) => [n.id, n]));
  const kids = new Map();
  let root = null;
  for (const n of nodes) {
    const p = n.parents.find((id) => byId.has(id));
    if (!p) { if (!root || n.kind === 'Cluster') root = n; continue; }
    if (!kids.has(p)) kids.set(p, []);
    kids.get(p).push(n);
  }
  for (const arr of kids.values()) arr.sort((a, b) => KIND_RANK(a.kind) - KIND_RANK(b.kind) || a.name.localeCompare(b.name));
  // Orphan nodes (parent filtered out) are attached to the root
  const placed = new Map();
  let row = 0, maxDepth = 0;
  const place = (n, depth) => {
    if (placed.has(n.id)) return placed.get(n.id).y;
    maxDepth = Math.max(maxDepth, depth);
    const ch = (kids.get(n.id) || []);
    let y;
    if (!ch.length) y = row++ * ROW_H;
    else { const ys = ch.map((c) => place(c, depth + 1)); y = (ys[0] + ys[ys.length - 1]) / 2; }
    placed.set(n.id, { x: depth * COL_W, y, n });
    return y;
  };
  if (root) place(root, 0);
  for (const n of nodes) if (!placed.has(n.id)) place(n, 1);

  const width = (maxDepth + 1) * COL_W - (COL_W - NODE_W) + PAD * 2;
  const height = Math.max(row, 1) * ROW_H - (ROW_H - NODE_H) + PAD * 2 + 10;
  let edges = '';
  for (const n of nodes) {
    const a = placed.get(n.id);
    for (const pid of n.parents) {
      const b = placed.get(pid);
      if (!b) continue;
      const x1 = b.x + NODE_W + PAD, y1 = b.y + NODE_H / 2 + PAD, x2 = a.x + PAD, y2 = a.y + NODE_H / 2 + PAD, mx = (x1 + x2) / 2;
      edges += `<path d="M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}"/>`;
    }
  }
  const tree = $('#tree');
  tree.style.width = `${width}px`;
  tree.style.height = `${height}px`;
  tree.innerHTML = `<svg class="edges" width="${width}" height="${height}">${edges}</svg>` + [...placed.values()].map(({ x, y, n }) => {
    const ks = kindStyle(n.kind);
    const dim = q && !n.name.toLowerCase().includes(q) && !n.kind.toLowerCase().includes(q);
    return `<div class="tnode h-${n.health}${state.selected === n.id ? ' selected' : ''}${dim ? ' dimmed' : ''}" data-id="${esc(n.id)}" style="left:${x + PAD}px;top:${y + PAD}px" title="${esc(n.message || n.name)}">
      <div class="kicon" style="background:${ks.col}">${ks.ab}</div>
      <div class="tbody"><div class="tkind">${esc(n.kind)}</div><div class="tname">${esc(n.name)}</div><div class="tinfo">${esc(n.info || n.version || '')}</div></div>
      ${healthIcon(n.health)}
      ${n.scalable ? `<span class="scale-badge">×${esc((n.info.match(/\/(\d+)/) || [])[1] ?? '')}</span>` : ''}
    </div>`;
  }).join('');
  $$('.tnode', tree).forEach((el) => (el.onclick = () => openPanel(state.tree.nodes.find((n) => n.id === el.dataset.id))));
}

// ---------------- side panel ----------------
let panelNode = null, panelTab = 'summary', panelObj = null;
function openPanel(node, tab = 'summary') {
  if (!node) return;
  panelNode = node; panelTab = tab; panelObj = null;
  state.selected = node.id;
  $$('.tnode').forEach((el) => el.classList.toggle('selected', el.dataset.id === node.id));
  $('#panelKind').textContent = `${node.kind} · ${node.apiVersion}`;
  $('#panelTitle').textContent = node.name;
  $('#panel').classList.add('open');
  $('#panel').setAttribute('aria-hidden', 'false');
  drawPanel();
}
function closePanel() {
  $('#panel').classList.remove('open');
  $('#panel').setAttribute('aria-hidden', 'true');
  state.selected = null; panelNode = null;
  $$('.tnode.selected').forEach((el) => el.classList.remove('selected'));
}
$('#panelClose').onclick = closePanel;
$$('#panelTabs button').forEach((b) => (b.onclick = () => { panelTab = b.dataset.tab; drawPanel(); }));

async function drawPanel() {
  const n = panelNode;
  $$('#panelTabs button').forEach((b) => b.classList.toggle('active', b.dataset.tab === panelTab));
  const body = $('#panelBody');
  body.innerHTML = '<div class="loading">Loading…</div>';
  const q = `apiVersion=${enc(n.apiVersion)}&kind=${enc(n.kind)}&namespace=${enc(n.namespace || '')}&name=${enc(n.name)}`;
  try {
    if (panelTab === 'events') {
      const evs = await api(`${mp(state.mgmt)}/events?namespace=${enc(n.namespace)}&kind=${enc(n.kind)}&name=${enc(n.name)}`);
      if (panelNode !== n) return;
      body.innerHTML = evs.length ? `<table class="grid"><thead><tr><th>Type</th><th>Reason</th><th>Message</th><th>Count</th><th>Age</th></tr></thead><tbody>
        ${evs.map((e) => `<tr><td>${e.type === 'Warning' ? healthBadge('Degraded', 'Warning') : '<span class="muted">Normal</span>'}</td><td><b>${esc(e.reason)}</b><br><span class="muted">${esc(e.source || '')}</span></td><td>${esc(e.message)}</td><td>${e.count ?? 1}</td><td class="muted">${age(e.last)}</td></tr>`).join('')}
        </tbody></table>` : '<div class="empty">No recent events</div>';
      return;
    }
    if (!panelObj) panelObj = await api(`${mp(state.mgmt)}/object?${q}`);
    if (panelNode !== n) return;
    if (panelTab === 'yaml') {
      body.innerHTML = `<div class="toolbar"><button class="btn sm" id="copyYaml">Copy</button></div><pre>${esc(panelObj.yaml)}</pre>`;
      $('#copyYaml').onclick = () => navigator.clipboard.writeText(panelObj.yaml).then(() => toast('YAML copied'));
      return;
    }
    const o = panelObj.object;
    const s = o.status || {};
    const conds = (s.v1beta2?.conditions || s.conditions || []);
    const labels = Object.entries(o.metadata?.labels || {});
    const owners = o.metadata?.ownerReferences || [];
    body.innerHTML = `
      ${n.scalable ? `<div class="panel-actions" data-need="operator"><b>Replicas</b><input type="number" min="0" id="scaleVal" value="${o.spec?.replicas ?? 0}"><button class="btn primary sm" id="scaleBtn">Scale</button>
        <span class="muted" style="font-size:12px">${state.tree?.cluster?.clusterClass ? 'Changes the Cluster topology (ClusterClass).' : `Changes ${esc(n.kind)}.spec.replicas.`}</span></div>` : ''}
      ${n.kind === 'Machine' && !o.metadata?.deletionTimestamp ? `<div class="panel-actions" data-need="operator"><button class="btn sm" id="replaceBtn">♻ Replace machine</button>
        <span class="muted" style="font-size:12px">Deletes it: ${'cluster.x-k8s.io/control-plane' in (o.metadata?.labels || {}) ? 'the control plane' : 'its MachineSet'} creates a new one.</span></div>` : ''}
      ${n.message ? `<div class="alert">${condMsg(n.message)}</div>` : ''}
      <table class="grid" style="box-shadow:none;border:1px solid var(--line)"><tbody>
        <tr><td class="muted" style="width:150px">Health</td><td>${healthBadge(n.health)}</td></tr>
        <tr><td class="muted">Kind</td><td>${esc(n.kind)} <span class="muted">(${esc(n.apiVersion)})</span></td></tr>
        <tr><td class="muted">Namespace / Name</td><td>${esc(n.namespace)} / <b>${esc(n.name)}</b></td></tr>
        ${s.phase ? `<tr><td class="muted">Phase</td><td>${esc(s.phase)}</td></tr>` : ''}
        ${o.spec?.replicas !== undefined ? `<tr><td class="muted">Replicas</td><td>desired ${o.spec.replicas} · current ${s.replicas ?? '—'} · ready ${s.readyReplicas ?? s.availableReplicas ?? '—'}${s.upToDateReplicas !== undefined ? ` · up to date ${s.upToDateReplicas}` : ''}</td></tr>` : ''}
        ${n.version ? `<tr><td class="muted">Version</td><td>${esc(n.version)}</td></tr>` : ''}
        ${s.nodeRef ? `<tr><td class="muted">Node</td><td>${esc(s.nodeRef.name)}</td></tr>` : ''}
        ${o.spec?.providerID ? `<tr><td class="muted">Provider ID</td><td class="mono">${esc(o.spec.providerID)}</td></tr>` : ''}
        ${owners.length ? `<tr><td class="muted">Owners</td><td>${owners.map((r) => `${esc(r.kind)}/${esc(r.name)}`).join('<br>')}</td></tr>` : ''}
        <tr><td class="muted">Created</td><td>${esc(o.metadata?.creationTimestamp || '')} <span class="muted">(${age(o.metadata?.creationTimestamp)} ago)</span></td></tr>
        ${labels.length ? `<tr><td class="muted">Labels</td><td>${labels.map(([k, v]) => `<span class="tag">${esc(k)}${v ? `=${esc(v)}` : ''}</span>`).join(' ')}</td></tr>` : ''}
      </tbody></table>
      ${conds.length ? `<h3 class="section">Conditions</h3><table class="grid" style="box-shadow:none;border:1px solid var(--line)"><thead><tr><th>Type</th><th>Status</th><th>Reason / message</th><th>Since</th></tr></thead><tbody>
        ${conds.map((c) => `<tr><td><b>${esc(c.type)}</b></td><td>${condStatus(c)}</td><td>${esc(c.reason || '')}${c.message ? `<div class="muted">${condMsg(c.message)}</div>` : ''}</td><td class="muted">${age(c.lastTransitionTime)}</td></tr>`).join('')}
      </tbody></table>` : ''}`;
    $('#replaceBtn')?.addEventListener('click', () => {
      const c = state.tree.cluster;
      openModal(`Replace machine ${n.name}?`, `<div class="alert info">Machine <b>${esc(n.name)}</b> and its server are deleted; a new machine with the same configuration takes its place.
        Its pods are evicted first (the node is drained).</div>`,
      [{ label: 'Cancel' }, { label: 'Replace', cls: 'danger solid', action: async () => {
        const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/machines/${enc(n.name)}/replace`, { method: 'POST', body: {} });
        toast(r.message);
        closePanel();
        state.refresh?.();
      } }]);
    });
    $('#scaleBtn')?.addEventListener('click', async () => {
      const c = state.tree.cluster;
      try {
        const r = await api(`${mp(c.management)}/clusters/${enc(c.namespace)}/${enc(c.name)}/scale`, { method: 'POST', body: { target: { apiVersion: n.apiVersion, kind: n.kind, name: n.name }, replicas: Number($('#scaleVal').value) } });
        toast(r.message);
        panelObj = null;
        state.refresh?.();
        setTimeout(() => panelNode === n && panelTab === 'summary' && drawPanel(), 600);
      } catch (e) { toast(e.message, true); }
    });
  } catch (e) {
    body.innerHTML = `<div class="alert">${esc(e.message)}</div>`;
  }
}

// ---------------- cluster creation ----------------
async function openCreate(mgmt, preselect) {
  // The cluster is created on one management cluster: pick it first (its ClusterClasses are loaded).
  let spokes = [];
  try { spokes = await api('/api/managements'); } catch (e) { toast(e.message, true); }
  spokes = (spokes || []).filter((sp) => sp.access === 'admin');
  if (!spokes.length) { toast('You are not admin of any management cluster: ask a hub administrator', true); location.hash = '#/clusters'; return; }
  mgmt = mgmt && spokes.some((sp) => sp.name === mgmt) ? mgmt : (spokes.find((sp) => sp.status?.health === 'Healthy') || spokes[0]).name;
  let ccData = { classes: [], clusterApiVersion: 'cluster.x-k8s.io/v1beta2' };
  try { ccData = await api(`${mp(mgmt)}/clusterclasses`); } catch (e) { toast(`${mgmt}: ${e.message}`, true); }
  // CNIs of the catalog (Helm), with the versions published in their repositories.
  let helmCnis = [];
  if (ccData.helmAddons) { try { helmCnis = await api('/api/addons/cni'); } catch (e) { toast(`CNI versions: ${e.message}`, true); } }
  const classes = ccData.classes;
  const versions = state.clusters.filter((c) => c.management === mgmt).map((c) => c.version).filter(Boolean).sort();
  const defVersion = versions[versions.length - 1] || 'v1.34.0';
  let mode = 'form';

  const body = `
    <div class="field" style="margin-bottom:14px"><label>Management cluster</label><select id="fMgmt">${spokes.map((sp) => `<option ${sp.name === mgmt ? 'selected' : ''} value="${esc(sp.name)}">${esc(sp.name)} — ${esc(HEALTH_LABEL[sp.status?.health] || '?')}</option>`).join('')}</select><div class="hint">The CAPI management cluster that will own the new cluster.</div></div>
    <div class="seg"><button data-mode="form">From a ClusterClass</button><button data-mode="yaml">YAML</button></div>
    <div id="cForm">
      ${ccData.topology && !ccData.topology.enabled ? `<div class="alert"><b>Clusters cannot be created from a ClusterClass here yet.</b> ${esc(ccData.topology.message)}<pre class="mono" style="white-space:pre-wrap;margin:6px 0 0">${esc((ccData.topology.fix || []).join('\n'))}</pre></div>` : ''}
      ${classes.length ? '<div id="ccBack" hidden><button class="link" type="button" id="fCatalogBack">← Back to the form</button></div>' : ''}
      <div class="cc-guide" id="ccCatalog" ${classes.length ? 'hidden' : ''}></div>
      <div class="form" id="fForm" ${classes.length ? '' : 'hidden'}>
        <div class="field"><label>Cluster name</label><input id="fName" placeholder="my-cluster" pattern="[a-z0-9-]+"></div>
        <div class="field"><label>ClusterClass</label><select id="fClass">${classes.map((c, i) => `<option value="${i}">${esc(c.namespace)}/${esc(c.name)}</option>`).join('')}</select><div class="hint" id="fClassHint"></div><button class="link" type="button" id="fAddClass" style="margin-top:6px;display:block;text-align:left">＋ Another infrastructure? Add a ClusterClass from the catalog (Docker, AWS…)</button></div>
        <div class="field"><label>Namespace</label><input id="fNs" value="${esc(classes[0]?.namespace || 'default')}"><div class="hint">Defaults to the ClusterClass namespace.</div></div>
        <div class="field"><label>Kubernetes version</label><input id="fVersion" value="${esc(defVersion)}" autocomplete="off"><div class="hint" id="fVersionHint"></div></div>
        <div class="field full" id="fVersionWarnBox"><div class="alert" id="fVersionWarn" hidden></div>${overrideHtml('fVersionOverride')}</div>
        <div class="field"><label>Control plane replicas</label><select id="fCp"><option>1</option><option selected>3</option><option>5</option></select></div>
        <div class="field"><label>Pod / service CIDRs</label><div style="display:flex;gap:6px"><input id="fPods" value="192.168.0.0/16"><input id="fSvc" value="10.128.0.0/12"></div></div>
        <div class="field"><label>Network plugin (CNI)</label><div style="display:flex;gap:6px"><select id="fCni" style="flex:1 1 0;min-width:0"></select><select id="fCniVer" hidden style="flex:0 0 130px;width:130px" title="Version (published in the chart's Helm repository)"></select></div><div class="hint" id="fCniHint"></div></div>
        <div class="field full"><label>Workers (MachineDeployments)</label><div id="fWorkers"></div><button class="btn sm" id="addWorker" type="button">＋ Add a pool</button></div>
        <div class="field full" id="fVars"></div>
      </div>
    </div>
    <div id="cYaml" hidden>
      <div class="field"><label>YAML manifest(s) — applied with server-side apply</label><textarea class="yaml" id="fYaml" spellcheck="false" placeholder="apiVersion: cluster.x-k8s.io/v1beta2&#10;kind: Cluster&#10;…"></textarea></div>
    </div>`;
  openModal('Create a cluster', body, [
    { label: 'Cancel' },
    { label: 'Preview YAML', id: 'bPreview', action: () => { $('#fYaml').value = buildYaml(); setMode('yaml'); return false; } },
    { label: 'Dry run', id: 'bDry', action: async () => { const r = await api(`${mp(mgmt)}/apply`, { method: 'POST', body: { yaml: currentYaml(), dryRun: true } }); toast(r.message); return false; } },
    { label: 'Create', cls: 'primary', id: 'bCreate', action: async () => {
      const r = await api(`${mp(mgmt)}/apply`, { method: 'POST', body: { yaml: currentYaml() } });
      toast(r.message);
      location.hash = '#/clusters';
      state.refresh?.();
    } },
  ]);

  const workers = [];
  const cls = () => classes[Number($('#fClass')?.value || 0)];
  const drawWorkers = () => {
    const wc = cls()?.workerClasses || [];
    $('#fWorkers').innerHTML = workers.map((w, i) => `<div class="workers-row">
      <select data-i="${i}" data-k="class">${wc.map((c) => `<option ${c === w.class ? 'selected' : ''}>${esc(c)}</option>`).join('')}</select>
      <input data-i="${i}" data-k="name" value="${esc(w.name)}" placeholder="name">
      <input data-i="${i}" data-k="replicas" type="number" min="0" value="${w.replicas}">
      <button class="icon-btn" data-rm="${i}" title="Remove">✕</button></div>`).join('') || '<div class="muted" style="margin-bottom:6px">No workers (control plane only)</div>';
    $$('#fWorkers [data-k]').forEach((el) => (el.oninput = () => { workers[el.dataset.i][el.dataset.k] = el.dataset.k === 'replicas' ? Number(el.value) : el.value; }));
    $$('#fWorkers [data-rm]').forEach((el) => (el.onclick = () => { workers.splice(Number(el.dataset.rm), 1); drawWorkers(); }));
  };
  const drawVars = () => {
    const vars = cls()?.variables || [];
    $('#fVars').innerHTML = vars.length ? `<label>ClusterClass variables</label><div class="form">${vars.map((v) => {
      const t = v.schema?.type; const def = v.schema?.default;
      return `<div class="field"><label style="text-transform:none;letter-spacing:0">${esc(v.name)}${v.required && def === undefined ? ' <span style="color:var(--degraded)" title="Required">*</span>' : ''} <span class="muted">(${esc(t || 'any')}${v.required && def !== undefined ? `, empty: ClusterClass default${def === '' ? ' (empty)' : ''}` : ''})</span></label>
        ${Array.isArray(v.schema?.enum) ? `<select data-var="${esc(v.name)}" data-type="${esc(t || '')}">${v.schema.enum.map((x) => `<option ${x === def ? 'selected' : ''} value="${esc(typeof x === 'object' ? JSON.stringify(x) : x)}">${esc(typeof x === 'object' ? JSON.stringify(x) : x)}</option>`).join('')}</select>`
          : `<input data-var="${esc(v.name)}" data-type="${esc(t || '')}" placeholder="${t === 'object' || t === 'array' ? 'JSON' : ''}" value="${def !== undefined && def !== '' ? esc(typeof def === 'object' ? JSON.stringify(def) : def) : ''}">`}
        ${v.schema?.description ? `<div class="hint">${esc(v.schema.description)}</div>` : ''}</div>`;
    }).join('')}</div>` : '';
  };
  const resetForClass = () => {
    const c = cls();
    workers.length = 0;
    if (c?.workerClasses?.length) workers.push({ class: c.workerClasses[0], name: 'md-0', replicas: 2 });
    if (c) $('#fNs').value = c.namespace;
    const labels = Object.entries(c?.clusterLabels || {}).map(([k, v]) => `${k}=${v}`);
    $('#fClassHint').textContent = [c?.description, labels.length ? `The cluster gets the label${labels.length > 1 ? 's' : ''} ${labels.join(', ')} (set by the ClusterClass, e.g. to install its add-ons).` : ''].filter(Boolean).join(' ');
    drawWorkers(); drawVars();
  };
  // CNI: charts of the catalog (Helm, any published version, if the Add-on Provider for Helm is installed) and
  // ClusterResourceSets offered in the namespace of the new cluster (fixed manifests).
  const nsNow = () => $('#fNs').value.trim() || 'default';
  const crsOptions = () => (ccData.cnis || []).filter((o) => o.namespace === nsNow());
  let proxy = null; // { key, yaml, labels, annotations } of the HelmChartProxies of the selected CNI version, for this cluster
  const pick = () => {
    const [kind, name] = ($('#fCni').value || ':').split(':');
    return kind === 'helm' ? { kind, a: helmCnis.find((x) => x.name === name) } : kind === 'crs' ? { kind, o: crsOptions().find((x) => x.name === name) } : { kind: 'none' };
  };
  const drawCni = () => {
    const prev = $('#fCni').value, crs = crsOptions();
    const helm = helmCnis.filter((a) => a.versions?.length);
    const def = helm.find((a) => a.default) ? `helm:${helm.find((a) => a.default).name}` : helm[0] ? `helm:${helm[0].name}`
      : crs.find((o) => o.default) ? `crs:${crs.find((o) => o.default).name}` : crs[0] ? `crs:${crs[0].name}` : '';
    const sel = (v) => ((prev || def) === v ? 'selected' : '');
    $('#fCni').innerHTML = (helm.length ? `<optgroup label="Choose the version">${helm.map((a) => `<option value="helm:${esc(a.name)}" ${sel(`helm:${a.name}`)}>${esc(a.displayName)}</option>`).join('')}</optgroup>` : '')
      + (crs.length ? `<optgroup label="Fixed version (platform team)">${crs.map((o) => `<option value="crs:${esc(o.name)}" ${sel(`crs:${o.name}`)}>${esc(o.displayName)}</option>`).join('')}</optgroup>` : '')
      + `<option value="" ${sel('')}>None: I install it myself</option>`;
    if (!$('#fCni').value) $('#fCni').value = '';
    cniChanged();
  };
  const cniChanged = () => {
    const p = pick();
    $('#fCniVer').hidden = p.kind !== 'helm';
    if (p.kind === 'helm') {
      const prev = $('#fCniVer').dataset.cni === p.a.name ? $('#fCniVer').value : '';
      $('#fCniVer').innerHTML = p.a.versions.map((v, i) => `<option ${prev ? (prev === v ? 'selected' : '') : (i === 0 ? 'selected' : '')}>${esc(v)}</option>`).join('');
      $('#fCniVer').dataset.cni = p.a.name;
      $('#fCniHint').textContent = `${p.a.description || ''} Installed by the Cluster API Add-on Provider for Helm (chart ${p.a.chartName}); the latest version is preselected.`;
      loadProxy();
    } else if (p.kind === 'crs') {
      if (p.o.podCidr) $('#fPods').value = p.o.podCidr;
      $('#fCniHint').textContent = `${p.o.description || ''} Installed by Cluster API (ClusterResourceSet ${p.o.name}).${p.o.podCidr ? ` Pod CIDR: ${p.o.podCidr}.` : ''}`;
    } else {
      $('#fCniHint').textContent = helmCnis.length || (ccData.cnis || []).length ? 'Without a CNI the nodes stay NotReady: install one with the kubeconfig.'
        : 'No CNI offered on this management cluster: install the Cluster API Add-on Provider for Helm (clusterctl init --addon helm), or install a CNI with the kubeconfig.';
    }
  };
  const loadProxy = async () => {
    const p = pick();
    if (p.kind !== 'helm') return;
    const cluster = $('#fName').value.trim();
    if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(cluster)) return; // checked again when the YAML is built
    const key = `${p.a.name}|${$('#fCniVer').value}|${nsNow()}|${cluster}`;
    if (proxy?.key === key) return;
    proxy = { key, loading: true };
    try {
      const r = await api(`${mp(mgmt)}/cni-proxy?name=${enc(p.a.name)}&version=${enc($('#fCniVer').value)}&namespace=${enc(nsNow())}&cluster=${enc(cluster)}`);
      if (proxy.key === key) proxy = { key, yaml: r.yaml, labels: r.labels, annotations: r.annotations };
    } catch (e) { proxy = null; toast(e.message, true); }
  };
  $('#fCni').onchange = cniChanged;
  $('#fCniVer').onchange = loadProxy;
  $('#fNs').addEventListener('input', () => { drawCni(); loadProxy(); });
  $('#fName').addEventListener('input', loadProxy);
  $('#fClass').onchange = () => { resetForClass(); drawCni(); };
  $('#addWorker').onclick = () => { workers.push({ class: cls()?.workerClasses?.[0] || '', name: `md-${workers.length}`, replicas: 1 }); drawWorkers(); };
  // Just installed from the catalog: preselected.
  const picked = preselect ? classes.findIndex((c) => c.namespace === preselect.namespace && c.name === preselect.name) : -1;
  if (picked >= 0) $('#fClass').value = String(picked);
  resetForClass();
  drawCni();
  // Versions of the ClusterClass's infrastructure (CAPD: node images that exist).
  let checkVersion = () => {};
  const wireClassVersions = async () => {
    const vl = await kubeVersions((cls()?.infraKind || '').replace(/Template$/, ''));
    $('#fVersionList')?.remove();
    if (vl.strict && !vl.versions.includes($('#fVersion').value.trim())) $('#fVersion').value = latestOf(vl.versions, minorOf($('#fVersion').value)) || vl.versions[0] || $('#fVersion').value;
    $('#fVersionHint').textContent = vl.versions.length ? `Suggestions: ${vl.source}.` : vl.error ? `Version list unavailable (${vl.error}).` : '';
    checkVersion = wireVersion($('#fVersion'), vl, $('#fVersionWarn'), $('#fVersionOverride'));
  };
  wireClassVersions();
  $('#fClass').addEventListener('change', wireClassVersions);

  function buildYaml() {
    const c = cls();
    if (!c) throw new Error('No ClusterClass');
    const name = $('#fName').value.trim();
    if (!/^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/.test(name)) throw new Error('Invalid name (lowercase letters, digits, dashes)');
    const ns = $('#fNs').value.trim() || 'default';
    checkVersion();
    const v1b2 = ccData.clusterApiVersion.endsWith('v1beta2');
    const J = JSON.stringify;
    const vars = [];
    for (const el of $$('#fVars [data-var]')) {
      const raw = el.value.trim();
      const def = c.variables.find((v) => v.name === el.dataset.var);
      // Empty: omitted, Cluster API fills in the ClusterClass default (also for a required variable with a default).
      if (!raw) { if (def?.required && def.schema?.default === undefined) throw new Error(`Required variable: ${el.dataset.var}`); continue; }
      let val = raw;
      if (['object', 'array', 'integer', 'number', 'boolean'].includes(el.dataset.type)) {
        try { val = JSON.parse(raw); } catch { throw new Error(`Variable ${el.dataset.var}: invalid JSON`); }
      }
      vars.push(`    - name: ${J(el.dataset.var)}\n      value: ${J(val)}`);
    }
    const classLines = v1b2
      ? `    classRef:\n      name: ${J(c.name)}${c.namespace !== ns ? `\n      namespace: ${J(c.namespace)}` : ''}`
      : `    class: ${J(c.name)}${c.namespace !== ns ? `\n    classNamespace: ${J(c.namespace)}` : ''}`;
    const p = pick();
    let cniLabels = {}, cniAnnotations = {}, proxyDoc = '';
    if (p.kind === 'crs') cniLabels = p.o.labels;
    if (p.kind === 'helm') {
      if (!proxy?.yaml || proxy.key !== `${p.a.name}|${$('#fCniVer').value}|${ns}|${name}`) { loadProxy(); throw new Error('Preparing the CNI, try again in a second'); }
      cniLabels = proxy.labels;
      cniAnnotations = proxy.annotations || {};
      // The HelmChartProxies first: this cluster's own, so that its CNI can be upgraded later.
      proxyDoc = `# ${p.a.displayName} ${$('#fCniVer').value}, installed by the Cluster API Add-on Provider for Helm\n${proxy.yaml}---\n`;
    }
    cniLabels = { ...(c.clusterLabels || {}), ...cniLabels }; // the labels the ClusterClass asks for
    const block = (key, m) => Object.keys(m).length ? `  ${key}:\n${Object.entries(m).map(([k, v]) => `    ${J(k)}: ${J(v)}`).join('\n')}\n` : '';
    const labels = block('labels', cniLabels) + block('annotations', cniAnnotations);
    return `${proxyDoc}apiVersion: ${ccData.clusterApiVersion}
kind: Cluster
metadata:
  name: ${J(name)}
  namespace: ${J(ns)}
${labels}spec:
  clusterNetwork:
    pods:
      cidrBlocks: [${J($('#fPods').value.trim())}]
    services:
      cidrBlocks: [${J($('#fSvc').value.trim())}]
    serviceDomain: cluster.local
  topology:
${classLines}
    version: ${J($('#fVersion').value.trim())}
    controlPlane:
      replicas: ${Number($('#fCp').value)}
${workers.length ? `    workers:\n      machineDeployments:\n${workers.map((w) => `      - class: ${J(w.class)}\n        name: ${J(w.name)}\n        replicas: ${Number(w.replicas)}`).join('\n')}\n` : ''}${vars.length ? `    variables:\n${vars.join('\n')}\n` : ''}`;
  }
  function currentYaml() { return mode === 'yaml' ? $('#fYaml').value : buildYaml(); }
  function setMode(m) {
    mode = m;
    $$('.seg button').forEach((b) => b.classList.toggle('active', b.dataset.mode === m));
    $('#cForm').hidden = m !== 'form';
    $('#cYaml').hidden = m !== 'yaml';
    // The catalog (no ClusterClass yet, or another one asked for) replaces the form: nothing to create from it.
    const inCatalog = m === 'form' && !$('#ccCatalog').hidden;
    $('#bPreview').hidden = m !== 'form' || inCatalog;
    $('#bDry').hidden = $('#bCreate').hidden = inCatalog;
  }
  const showCatalog = (on) => {
    $('#ccCatalog').hidden = !on;
    $('#fForm').hidden = on;
    if ($('#ccBack')) $('#ccBack').hidden = !on;
    $('#modal .modal').classList.toggle('wide', on);
    setMode('form');
    if (on) renderClassCatalog($('#ccCatalog'), mgmt, { intro: !classes.length, then: 'then this form shows it', onInstalled: (ns, name) => openCreate(mgmt, { namespace: ns, name }) });
  };
  $('#fAddClass').onclick = () => showCatalog(true);
  if ($('#fCatalogBack')) $('#fCatalogBack').onclick = () => showCatalog(false);
  $$('.seg button').forEach((b) => (b.onclick = () => setMode(b.dataset.mode)));
  $('#fMgmt').onchange = (e) => openCreate(e.target.value);
  setMode(mode);
  if (!classes.length) showCatalog(true);
}

// ---------------- ClusterClass catalog ----------------
// A management cluster fresh from `clusterctl init` has providers but no ClusterClass: nothing to create a cluster from.
// The catalog explains what a ClusterClass is, offers the ready-to-use ones that match the installed infrastructure
// providers, says what to install first when one is missing, and installs the chosen one (admins of the environment).
async function renderClassCatalog(el, mgmt, { onInstalled, intro = true, then = '' } = {}) {
  el.innerHTML = '<div class="loading">Looking at the providers of this management cluster and their releases…</div>';
  let cat;
  try { cat = await api(`${mp(mgmt)}/clusterclass-catalog`); } catch (e) { el.innerHTML = `<div class="alert">${esc(e.message)}</div>`; return; }
  const canInstall = allowed('admin', mgmt);
  const cmds = {};
  const pre = (id, lines) => { cmds[id] = lines.join('\n'); return `<div style="position:relative"><pre class="mono">${esc(cmds[id])}</pre><button class="btn sm" data-cc-copy="${id}" style="position:absolute;top:4px;right:4px">Copy</button></div>`; };
  const card = (t) => {
    const installed = t.installed.length ? `<span class="tag" title="A ClusterClass ${esc(t.name)} exists in these namespaces">installed in ${t.installed.map(esc).join(', ')}</span>` : '';
    const state = (t.available ? '<span class="tag ok">Ready to install</span>' : '<span class="tag warn">Needs setup first</span>')
      + (t.provider === 'docker' && t.available && t.source === 'builtin' ? ' <span class="tag">best for a first try</span>' : '')
      + (t.source === 'release' ? ` <span class="tag" title="Read from the GitHub release of the provider">published by ${esc(providerName(t.provider))} ${esc(t.version)}</span>` : '');
    let body = '';
    if (!t.available) {
      body = `<div class="sub">What is missing</div><p style="color:var(--text)">${esc(t.reason)}</p>
        <div class="sub">Run with a kubeconfig of ${esc(mgmt)}, then come back here</div>${pre(`fix-${t.id}`, t.fix || [])}`;
    } else {
      if (t.before?.length) body += `<div class="sub">Before your first cluster</div><ul>${t.before.map((b) => `<li>${esc(b)}</li>`).join('')}</ul>`;
      body += canInstall
        ? `<div class="sub">Namespace of your clusters</div>
           <div class="cc-install"><input data-cc-ns="${esc(t.id)}" value="${esc(t.installed.includes('default') ? '' : 'default')}" placeholder="namespace" title="The ClusterClass is installed in this namespace; the clusters created from it live there too (created if needed)">
           <button class="btn primary" data-cc-install="${esc(t.id)}">${t.source === 'release' ? 'Review and install' : `Install ${esc(t.name)}`}</button></div>
           <div class="hint">Created if it does not exist. Keep <b>default</b> if you are not sure.</div>
           <div data-cc-review="${esc(t.id)}"></div>`
        : '<p>Ask an administrator of this environment to install it: you need the admin role on this management cluster.</p>';
    }
    if (t.source === 'builtin' && !t.tested) body += '<p>Validated offline; not tested end to end on a real account yet.</p>';
    if (t.source === 'release') body += '<p>Maintained by the provider, not tested by ClusterDeck: read its documentation for the prerequisites (accounts, images, networks).</p>';
    return `<div class="cc-card ${t.available ? 'ok' : ''}">
      <h4>${esc(t.title)} ${state} ${installed}</h4>
      <p>${esc(t.description)}</p>
      ${body}
      ${t.docs ? `<a href="${esc(t.docs)}" target="_blank" rel="noopener" style="font-size:12.5px">${t.source === 'release' ? 'Release and documentation' : 'Documentation'} ↗</a>` : ''}
    </div>`;
  };
  // Entries of the installed providers first (built-in, then published), the others only say what to install.
  const rank = (t) => (cat.infraProviders.includes(t.provider) ? 0 : 2) + (t.source === 'release' ? 1 : 0);
  const templates = [...cat.templates].sort((a, b) => rank(a) - rank(b));
  const noInfra = !cat.infraProviders.length;
  const topo = cat.topology || { enabled: true };
  el.innerHTML = `
    ${intro ? '' : `<p class="lead">Add a ClusterClass to <b>${esc(mgmt)}</b>: the ones matching its infrastructure providers install with one click, the others say what to install first.</p>`}
    ${intro ? `<p class="lead">A <b>ClusterClass</b> is the blueprint of your clusters: where their machines run (Docker, AWS…), how the control plane and the workers are built, and the options offered when you create one. Cluster API creates clusters from a ClusterClass, and <b>${esc(mgmt)}</b> has none yet. Install a ready-to-use one below: it takes a few seconds${then ? `, ${then}` : ''}.</p>
    <div class="cc-steps"><span class="on"><b>1</b>Install a ClusterClass</span>→<span><b>2</b>Describe your cluster</span>→<span><b>3</b>Create it: ClusterDeck follows its progress</span></div>` : ''}
    ${topo.enabled ? '' : `<div class="alert"><b>ClusterClasses are turned off.</b> ${esc(topo.message)}${pre('topology', topo.fix || [])}</div>`}
    ${noInfra ? `<div class="alert">No infrastructure provider is installed on <b>${esc(mgmt)}</b> with <code>clusterctl</code>, so Cluster API cannot create machines yet. Install one with <code>clusterctl</code> and a kubeconfig of this management cluster. To try ClusterDeck on a laptop (a kind cluster with the Docker socket mounted, see the <a href="https://cluster-api.sigs.k8s.io/user/quick-start" target="_blank" rel="noopener">Cluster API quick start</a>):${pre('init-docker', ['clusterctl init --infrastructure docker --addon helm'])}</div>`
      : `<p class="muted" style="margin:0 0 10px">Infrastructure provider${cat.infraProviders.length > 1 ? 's' : ''} on ${esc(mgmt)}: ${cat.infraProviders.map((p) => `<span class="tag">${esc(p)}</span>`).join(' ')}</p>`}
    ${!cat.helmAddons && !noInfra ? `<div class="alert info">Recommended: install the Cluster API Add-on Provider for Helm too, so ClusterDeck installs the network plugin (Calico or Cilium) of each new cluster for you. Without a network plugin the nodes stay <b>NotReady</b>.${pre('init-helm', ['clusterctl init --addon helm'])}</div>` : ''}
    <div class="cc-cards">${templates.map(card).join('')}</div>
    ${cat.errors?.length ? `<p class="muted" style="margin:10px 0 0;font-size:12.5px">Not shown: ${cat.errors.map(esc).join('; ')}.</p>` : ''}
    ${cat.otherProviders?.length ? `<details class="cc-others" ${noInfra ? 'open' : ''}>
      <summary>Other infrastructures (${cat.otherProviders.length}): install their provider, and their ClusterClasses appear here</summary>
      <p class="muted" style="margin:8px 0;font-size:12.5px">Run the command with a kubeconfig of ${esc(mgmt)}. Most providers need credentials or settings first (environment variables): see <a href="https://cluster-api.sigs.k8s.io/user/quick-start#initialization-for-common-providers" target="_blank" rel="noopener">the Cluster API quick start</a> and the documentation of the provider. Then reopen this catalog: the ClusterClasses the provider publishes with its release are offered.</p>
      <div class="cc-other-list">${cat.otherProviders.map((o) => `<div class="cc-other">
        <b>${esc(o.title)}</b>
        <div style="position:relative"><code class="mono">${esc(o.init)}</code><button class="btn sm" data-cc-copy="other-${esc(o.name)}">Copy</button></div>
        <a href="https://github.com/${esc(o.repo)}#readme" target="_blank" rel="noopener">Documentation ↗</a>
      </div>`).join('')}</div>
    </details>` : ''}
    <p class="muted" style="margin:12px 0 0;font-size:12.5px">Have your own ClusterClass? Apply it on ${esc(mgmt)} with <code>kubectl apply</code> (or the YAML mode of the creation form): ClusterDeck offers it as soon as it exists.</p>`;
  (cat.otherProviders || []).forEach((o) => { cmds[`other-${o.name}`] = o.init; });
  const wireCopy = () => $$('[data-cc-copy]', el).forEach((b) => (b.onclick = () => navigator.clipboard.writeText(cmds[b.dataset.ccCopy]).then(() => toast('Command copied'))));
  wireCopy();
  const install = async (t, ns, variables, btn) => {
    btn.disabled = true; const label = btn.textContent; btn.textContent = 'Installing…';
    try {
      const r = await api(`${mp(mgmt)}/clusterclass-catalog/${enc(t.id)}/install`, { method: 'POST', body: { namespace: ns, variables } });
      toast(r.message.split('\n')[0]);
      onInstalled?.(r.namespace || ns, r.clusterClass || t.name);
    } catch (e) {
      toast(e.message, true);
      btn.disabled = false; btn.textContent = label;
    }
  };
  // A file published by a provider: its variables and objects are shown first, then installed with the values.
  const review = async (t, ns, box, btn) => {
    box.innerHTML = '<div class="loading">Reading the file of the release…</div>';
    let p;
    try { p = await api(`${mp(mgmt)}/clusterclass-catalog/${enc(t.id)}/preview?namespace=${enc(ns)}`); } catch (e) { box.innerHTML = `<div class="alert">${esc(e.message)}</div>`; return; }
    const objs = `<div class="sub">It creates</div><ul>${p.objects.map((o) => `<li>${esc(o.kind)} <b>${esc(o.name)}</b>${!o.managed ? ' <span class="tag warn">outside Cluster API</span>' : !o.served ? ' <span class="tag warn">type unknown here</span>' : ''}</li>`).join('')}</ul>`;
    if (p.problem) {
      box.innerHTML = `${objs}<div class="alert" style="margin:6px 0 0">${esc(p.problem)}</div>${p.command ? `<div class="sub">Instead, with an administrator's kubeconfig</div>${pre(`cmd-${t.id}`, [p.command])}` : ''}`;
      wireCopy();
      return;
    }
    box.innerHTML = `${objs}
      ${p.variables.length ? `<div class="sub">Variables of the file</div><div class="cc-vars">${p.variables.map((v) => `<label title="${esc(v.name)}"><span>${esc(v.name)}${v.required ? ' <b style="color:var(--degraded)">*</b>' : ''}</span><input data-cc-var="${esc(v.name)}" value="${esc(v.default || '')}" placeholder="${v.required ? 'required' : 'empty'}"></label>`).join('')}</div>
        <div class="hint">Like <code>clusterctl generate</code>: each \${VARIABLE} of the file gets this value (NAMESPACE is the namespace above). Variables only used by the Cluster of a cluster template can stay empty.</div>` : ''}
      <div class="cc-install" style="margin-top:6px"><button class="btn primary" data-cc-go>Install in ${esc(ns)}</button></div>`;
    $('[data-cc-go]', box).onclick = (ev) => {
      const variables = {};
      $$('[data-cc-var]', box).forEach((i) => { variables[i.dataset.ccVar] = i.value.trim(); });
      install(t, ns, variables, ev.target);
    };
    btn.textContent = 'Review again';
  };
  $$('[data-cc-install]', el).forEach((b) => (b.onclick = () => {
    const t = cat.templates.find((x) => x.id === b.dataset.ccInstall);
    const ns = ($(`[data-cc-ns="${CSS.escape(t.id)}"]`, el).value || '').trim() || 'default';
    if (t.source === 'release') review(t, ns, $(`[data-cc-review="${CSS.escape(t.id)}"]`, el), b);
    else install(t, ns, {}, b);
  }));
}
const PROVIDER_NAMES = { docker: 'Docker', aws: 'AWS', azure: 'Azure', gcp: 'Google Cloud', vsphere: 'vSphere', openstack: 'OpenStack' };
function providerName(p) { return PROVIDER_NAMES[p] || p; }

// ---------------- hub: management clusters ----------------
const TYPE_LABEL = { CoreProvider: 'Core', BootstrapProvider: 'Bootstrap', ControlPlaneProvider: 'Control plane', InfrastructureProvider: 'Infrastructure', IPAMProvider: 'IPAM', AddonProvider: 'Add-on', RuntimeExtensionProvider: 'Runtime extension' };
const SOURCE_LABEL = { token: 'ServiceAccount token', kubeconfig: 'Hub kubeconfig context', 'in-cluster': 'Hub cluster (in-cluster)', demo: 'Demo' };

function renderManagements() {
  setNav('management');
  setCrumbs([{ label: 'Management clusters' }]);
  closePanel();
  $('#view').innerHTML = `
    <div class="toolbar">
      <button class="btn primary" data-need="hub" id="hAdd">＋ Register a management cluster</button>
      <button class="btn" id="hRefresh">⟳ Refresh</button>
      <span class="spacer"></span><span class="muted" id="hStore"></span>
    </div>
    <div id="hubList"><div class="loading">Loading…</div></div>`;
  $('#hAdd').onclick = openRegister;
  $('#hRefresh').onclick = () => loadManagements().then(() => toast('Refreshed'));
  $('#hStore').textContent = `Registrations stored in: ${state.info.store}`;
  state.refresh = loadManagements;
  state.pageTimer = setInterval(() => document.visibilityState === 'visible' && loadManagements(), 10000);
  loadManagements();
}

async function loadManagements() {
  let spokes;
  try { spokes = await api('/api/managements'); } catch (e) { $('#hubList').innerHTML = `<div class="alert">${esc(e.message)}</div>`; return; }
  updateHubBadge(spokes);
  if (!$('#hubList')) return;
  if (!spokes.length) {
    $('#hubList').innerHTML = `<div class="empty"><h3>No management clusters</h3><p>Register a CAPI management cluster so the hub can watch it.</p><button class="btn primary" data-need="hub" id="hAdd2">＋ Register a management cluster</button></div>`;
    $('#hAdd2').onclick = openRegister;
    return;
  }
  $('#hubList').innerHTML = `<div class="tiles">${spokes.map((sp) => {
    const m = sp.status || { health: 'Unknown', problems: [], nodes: [], components: [], counts: {} };
    const nodesReady = m.nodes.filter((n) => n.ready).length;
    const ctls = m.components.flatMap((c) => c.controllers);
    return `<div class="tile h-${m.health}" data-name="${esc(sp.name)}" data-m="${esc(sp.name)}">
      <div class="tile-head">${healthIcon(m.health)}<span class="name">${esc(sp.name)}</span>${envTag(sp.env)}</div>
      <dl class="kv">
        <dt>Credentials</dt><dd>${esc(SOURCE_LABEL[sp.source] || sp.source)}</dd>
        <dt>Health</dt><dd>${healthBadge(m.health)}</dd>
        <dt>API server</dt><dd class="mono" title="${esc(m.server || sp.server || '')}">${esc(m.server || sp.server || (sp.context ? `context ${sp.context}` : '—'))}</dd>
        <dt>Kubernetes</dt><dd>${esc(m.kubernetesVersion || '—')}${m.kubernetesVersion ? ` <span class="muted">· ${m.latencyMs} ms</span>` : ''}</dd>
        <dt>CAPI</dt><dd>${esc(m.components.find((c) => c.type === 'CoreProvider')?.version || '—')}</dd>
        <dt>Nodes</dt><dd>${m.nodes.length ? bar(nodesReady, m.nodes.length) : '—'}</dd>
        <dt>Controllers</dt><dd>${ctls.length ? bar(ctls.filter((c) => c.health === 'Healthy').length, ctls.length) : '—'}</dd>
        <dt>Clusters</dt><dd>${m.counts.clusters ?? '—'} <span class="muted">· ${m.counts.machinesReady ?? 0}/${m.counts.machines ?? 0} machines ready</span></dd>
        <dt>Registered</dt><dd>${sp.added ? `${age(sp.added)} ago` : '—'}</dd>
      </dl>
      ${m.problems.length ? `<div class="tile-msg" title="${esc(m.problems.join('\n'))}">${esc(m.problems[0])}${m.problems.length > 1 ? ` (+${m.problems.length - 1})` : ''}</div>` : ''}
      <div class="tile-actions">
        <a class="btn sm" data-act="clusters" href="#/clusters">Clusters</a>
        <span class="spacer" style="flex:1"></span>
        <button class="btn sm danger" data-need="hub" data-act="unregister">Unregister</button>
      </div>
    </div>`;
  }).join('')}</div>`;
  $$('#hubList .tile').forEach((el) => {
    const name = el.dataset.name;
    el.onclick = (e) => {
      const act = e.target.closest('[data-act]')?.dataset.act;
      if (act === 'clusters') { state.filters.mgmt = [name]; saveFilters(); return; }
      if (act === 'unregister') return confirmUnregister(name);
      location.hash = `#/managements/${enc(name)}`;
    };
  });
}

function openSetEnv(name, env) {
  openModal(`Environment of ${name}`, `
    <div class="form"><div class="field full"><label>Environment</label><input id="seEnv" list="envList" value="${esc(env || '')}" placeholder="dev, recette, prd… (empty: none)">${envDatalist()}
      <div class="hint">Users get their role on this management cluster from its environment. Changing it changes who can see and act on it, immediately.</div></div></div>`,
  [{ label: 'Cancel' }, { label: 'Save', cls: 'primary', action: async () => {
    const r = await api(`/api/managements/${enc(name)}`, { method: 'PATCH', body: { env: $('#seEnv').value.trim() } });
    toast(r.message);
    await refreshBadge();
    state.refresh?.();
  } }]);
}

function confirmUnregister(name) {
  openModal(`Unregister ${name}?`, `
    <div class="alert info">The hub stops watching <b>${esc(name)}</b> and forgets its credentials. Nothing changes on the management cluster or its workload clusters.
    If it was registered with a ServiceAccount, you can remove it there with <code>kubectl delete clusterrolebinding,clusterrole capi-dashboard-manager; kubectl delete ns capi-dashboard</code>.</div>`,
  [{ label: 'Cancel' }, { label: 'Unregister', cls: 'danger solid', action: async () => {
    const r = await api(`/api/managements/${enc(name)}`, { method: 'DELETE' });
    toast(r.message);
    if (location.hash.startsWith(`#/managements/${enc(name)}`)) location.hash = '#/managements'; else state.refresh?.();
  } }]);
}

function openRegister() {
  const ctxs = state.info.kubeContexts || [];
  const cur = state.info.currentKubeContext || ctxs[0] || '';
  const slug = (v) => v.toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 63);
  let mode = ctxs.length ? 'context' : 'token';
  openModal('Register a management cluster', `
    <div class="seg"><button data-mode="context" ${ctxs.length ? '' : 'disabled title="The hub has no kubeconfig"'}>From a kubeconfig context</button><button data-mode="token">Server URL + token</button></div>
    <div class="form">
      <div class="field"><label>Name</label><input id="rName" placeholder="mgmt-eu" value="${esc(slug(cur))}"><div class="hint">How the hub names this management cluster (lowercase letters, digits, dashes).</div></div>
      <div class="field"><label>Environment</label><input id="rEnv" list="envList" placeholder="dev, recette, prd…" value="${esc(guessEnv(cur))}">${envDatalist()}<div class="hint">Access rights are given per environment.</div></div>
    </div>
    <div id="rContext" class="form" style="margin-top:14px">
      <div class="field"><label>Kubeconfig context</label><select id="rCtx">${ctxs.map((c) => `<option ${c === cur ? 'selected' : ''}>${esc(c)}</option>`).join('')}</select></div>
      <div class="field"><label>Credentials the hub will use</label><select id="rHow">
        <option value="context">Create a ServiceAccount (recommended)</option>
        <option value="kubeconfig">Use this kubeconfig context directly</option></select></div>
      <div class="field full" id="rSaHelp"><div class="alert info" style="margin:0">Like <code>argocd cluster add</code>: your context is used <b>once</b> to create the <code>capi-dashboard-manager</code> ServiceAccount, ClusterRole and token in the <code>capi-dashboard</code> namespace of the management cluster. The hub then only stores that token.</div></div>
      <div class="field full" id="rOverrideF"><label>API server URL seen from the hub (optional)</label><input id="rOverride" placeholder="Defaults to the kubeconfig server URL"><div class="hint">Set it when the hub reaches the API server at another address than your kubeconfig does.</div></div>
    </div>
    <div id="rToken" class="form" style="margin-top:14px" hidden>
      <div class="field full"><label>API server URL</label><input id="rServer" placeholder="https://mgmt.example.com:6443"></div>
      <div class="field full"><label>CA certificate (PEM)</label><textarea class="yaml" id="rCA" style="min-height:110px" spellcheck="false" placeholder="-----BEGIN CERTIFICATE-----"></textarea></div>
      <div class="field full"><label>ServiceAccount token</label><textarea class="yaml" id="rTok" style="min-height:80px" spellcheck="false"></textarea>
        <div class="hint">On the management cluster: <code>kubectl apply -f deploy/spoke-rbac.yaml</code>, then<br><code>kubectl -n capi-dashboard get secret capi-dashboard-manager-token -o jsonpath='{.data.token}' | base64 -d</code> (and <code>{.data.ca\\.crt}</code> for the CA).</div></div>
      <div class="field full"><label style="text-transform:none;letter-spacing:0;display:flex;gap:6px;align-items:center"><input type="checkbox" id="rInsecure" style="width:auto"> Skip TLS verification (not recommended: the CA is then ignored)</label></div>
    </div>`,
  [{ label: 'Cancel' }, { label: 'Register', cls: 'primary', action: async () => {
    const body = { name: $('#rName').value.trim(), env: $('#rEnv').value.trim() };
    if (mode === 'context') Object.assign(body, { mode: $('#rHow').value, context: $('#rCtx').value, serverOverride: $('#rOverride').value.trim() });
    else Object.assign(body, { mode: 'token', server: $('#rServer').value.trim(), caData: $('#rInsecure').checked ? '' : $('#rCA').value.trim(), token: $('#rTok').value.trim(), insecure: $('#rInsecure').checked });
    toast('Connecting…');
    const r = await api('/api/managements', { method: 'POST', body });
    toast(r.message);
    location.hash = '#/managements';
    state.refresh?.();
  } }]);
  const setMode = (m) => {
    mode = m;
    $$('.seg button').forEach((b) => b.classList.toggle('active', b.dataset.mode === m));
    $('#rContext').hidden = m !== 'context';
    $('#rToken').hidden = m !== 'token';
  };
  const syncHow = () => { const sa = $('#rHow').value === 'context'; $('#rSaHelp').hidden = !sa; $('#rOverrideF').hidden = !sa; };
  $$('.seg button').forEach((b) => (b.onclick = () => !b.disabled && setMode(b.dataset.mode)));
  $('#rCtx').onchange = (e) => { $('#rName').value = slug(e.target.value); $('#rEnv').value = guessEnv(e.target.value); };
  $('#rHow').onchange = syncHow;
  $('#rInsecure').onchange = (e) => { $('#rCA').disabled = e.target.checked; };
  syncHow();
  setMode(mode);
}

function renderManagementDetail(name) {
  setNav('management');
  setCrumbs([{ label: 'Management clusters', href: '#/managements' }, { label: name }]);
  closePanel();
  $('#view').innerHTML = '<div class="loading">Loading… (checking etcd, leaders, webhooks)</div>';
  state.refresh = () => loadManagementDetail(name);
  // Controllers, etcd and leases are not watched continuously: this page refreshes every 10 s.
  state.pageTimer = setInterval(() => document.visibilityState === 'visible' && loadManagementDetail(name), 10000);
  loadManagementDetail(name);
}

const fmtBytes = (n) => {
  if (!n) return '0 B';
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return `${(n / 1024 ** i).toFixed(i ? 1 : 0)} ${u[i]}`;
};
const leaderTag = '<span class="tag leader" title="Current leader">★ leader</span>';
const logsBtn = (ns, pod, label = 'Logs') => `<button class="btn xs" data-logs="${esc(ns)}|${esc(pod)}" title="Show the logs of ${esc(pod)}">${label}</button>`;
const tabBadge = (h, n) => (h && h !== 'Healthy' ? `<span class="tab-dot h-${h}">${healthIcon(h)}</span>` : '') + (n != null ? `<span class="tab-count">${n}</span>` : '');

state.mTab = 'overview';

async function loadManagementDetail(name) {
  let m, cc;
  try {
    [m, cc] = await Promise.all([api(`/api/managements/${enc(name)}`), api(`${mp(name)}/clusterclasses`).catch(() => null)]);
  } catch (e) {
    if ($('#mgmtView') || $('#view .loading')) $('#view').innerHTML = `<div class="alert">${esc(e.message)}</div>`;
    return;
  }
  if (location.hash !== `#/managements/${enc(name)}`) return;
  const scroll = window.scrollY;
  const nodesReady = m.nodes.filter((n) => n.ready).length;
  const ctls = m.components.flatMap((c) => c.controllers);
  const ctlsOk = ctls.filter((c) => c.health === 'Healthy').length;
  const e = m.etcd;
  const a = m.apiServer;
  const leadersBad = m.leaders.filter((l) => l.stale).length;
  const hooksBad = m.webhooks.filter((w) => w.health !== 'Healthy').length;
  const cpBad = m.controlPlane.some((p) => !p.ready) || (a && (!a.ready || a.liveInstances < a.instances));
  const cpHealth = e?.visible && e.health !== 'Healthy' ? e.health : cpBad ? 'Degraded' : 'Healthy';
  const cr = m.credentials || {};
  const credCell = !cr.canRotate ? '<div class="val muted">Kubeconfig</div><div class="sub">no token stored by the hub</div>'
    : cr.tokenExpiry ? `<div class="val ${cr.rotationError ? 'warn' : ''}">expires in ${age(new Date(2 * Date.now() - new Date(cr.tokenExpiry)).toISOString())}</div><div class="sub" title="${esc(cr.rotationError || '')}">${cr.rotationError ? `⚠ rotation failed: ${esc(cr.rotationError)}` : `rotated ${age(cr.tokenRotated)} ago · auto-renewed`}</div>`
    : `<div class="val warn">long-lived token</div><div class="sub" title="${esc(cr.rotationError || '')}">${cr.rotationError ? `⚠ ${esc(cr.rotationError)}` : 'will be replaced by a short-lived one'}</div>`;

  const etcdCell = !e ? '<div class="val">—</div><div class="sub">not checked</div>'
    : !e.visible ? `<div class="val muted">External</div><div class="sub">${esc(e.message)}</div>`
    : !e.members.length ? `<div class="val">${healthBadge('Unknown')}</div><div class="sub" title="${esc(e.message)}">${esc(e.message)}</div>`
    : `<div class="val">${bar(e.healthy, e.members.filter((x) => !x.learner).length)}</div><div class="sub">Leader <b>${esc(e.leader || 'NONE')}</b> · fault tolerance ${e.faultTolerance}</div>`;
  const certCell = a?.certNotAfter ? `<div class="val ${a.certDaysLeft < 30 ? 'warn' : ''}">${a.certDaysLeft} days</div><div class="sub">until ${new Date(a.certNotAfter).toLocaleDateString()}</div>` : '<div class="val">—</div><div class="sub">&nbsp;</div>';

  const tabs = [
    ['overview', 'Overview', tabBadge(m.components.some((c) => c.health !== 'Healthy') || nodesReady < m.nodes.length ? 'Degraded' : null)],
    ['controlplane', 'Control plane & etcd', tabBadge(cpHealth)],
    ['leaders', 'Leader election', tabBadge(leadersBad ? 'Degraded' : null, m.leaders.length)],
    ['webhooks', 'Webhooks', tabBadge(hooksBad ? 'Degraded' : null, m.webhooks.length)],
    ['events', 'Warnings', tabBadge(null, m.warnings.length)],
    ['providers', 'Provider updates', ''],
  ];

  $('#view').innerHTML = `<div id="mgmtView">
    <div class="toolbar" data-m="${esc(name)}"><button class="btn" id="mRefresh">⟳ Refresh</button><a class="btn" id="mClusters" href="#/clusters">Its clusters</a><button class="btn" id="mShell" title="Run kubectl commands on this management cluster">›_ kubectl</button><a class="btn" data-need="admin" id="mCreate" href="#/new">＋ Create a cluster here</a>
      <span class="env-chip" title="Environment: access rights are given per environment">${envTag(m.env)}${'<button class="link" data-need="hub" id="mEnv">edit</button>'}</span>
      <span class="spacer"></span><span class="muted">Checked ${age(m.checkedAt)} ago</span>${cr.canRotate ? '<button class="btn" data-need="admin" id="mRotate" title="Get a new short-lived token for the hub">⟳ Rotate token</button>' : ''}<button class="btn danger" data-need="hub" id="mUnregister">Unregister</button></div>
    ${m.problems.length ? `<ul class="problems">${m.problems.map((p) => `<li>${esc(p)}</li>`).join('')}</ul>` : ''}
    <div class="summary">
      <div><label>Overall health</label><div class="val">${healthBadge(m.health)}</div><div class="sub">${m.problems.length ? `${m.problems.length} problem(s)` : 'No problems'}</div></div>
      <div><label>API server</label><div class="val">${esc(m.kubernetesVersion || '—')}</div><div class="sub">${m.kubernetesVersion ? `Latency ${m.latencyMs} ms${a && a.instances ? ` · ${a.liveInstances}/${a.instances} live` : ''}` : 'Unreachable'}</div></div>
      <div><label>etcd</label>${etcdCell}</div>
      <div><label>API certificate</label>${certCell}</div>
      <div><label>Hub token</label>${credCell}</div>
      <div><label>Nodes</label><div class="val">${bar(nodesReady, m.nodes.length)}</div><div class="sub">&nbsp;</div></div>
      <div><label>Controllers</label><div class="val">${bar(ctlsOk, ctls.length)}</div><div class="sub">${m.components.length} component(s)</div></div>
      <div><label>Managed objects</label><div class="val">${m.counts.clusters} cluster(s)</div><div class="sub">${m.counts.machinesReady}/${m.counts.machines} machines ready · ${m.counts.clusterClasses} ClusterClass</div></div>
    </div>
    <div class="tabs mtabs">${tabs.map(([k, l, b]) => `<button data-mtab="${k}" class="${state.mTab === k ? 'active' : ''}">${l}${b}</button>`).join('')}</div>
    <div id="mTabBody">${mgmtTab(m, cc)}</div>
  </div>`;
  window.scrollTo(0, scroll);
  $$('[data-mtab]').forEach((b) => (b.onclick = () => { state.mTab = b.dataset.mtab; loadManagementDetail(name); }));
  $$('[data-logs]').forEach((b) => (b.onclick = () => { const [ns, pod] = b.dataset.logs.split('|'); openLogs(name, ns, pod); }));
  $('#mRefresh').onclick = () => loadManagementDetail(name).then(() => toast('Refreshed'));
  $('#mClusters').onclick = () => { state.filters.mgmt = [name]; saveFilters(); };
  $('#mShell').onclick = () => openShell(name);
  $('#mCreate').onclick = (ev) => { ev.preventDefault(); openCreate(name); };
  $('#mUnregister').onclick = () => confirmUnregister(name);
  if (state.mTab === 'providers') loadProviderUpdates(name);
  $('#mEnv').onclick = () => openSetEnv(name, m.env);
  // ClusterClasses: the catalog right away when there is none, on demand otherwise.
  const classCatalog = () => renderClassCatalog($('#mClassCatalog'), name, { intro: !$('#mAddClass'), then: 'then <b>＋ Create a cluster here</b> offers it', onInstalled: () => loadManagementDetail(name) });
  if ($('#mClassCatalog') && !$('#mClassCatalog').hidden) classCatalog();
  if ($('#mAddClass')) $('#mAddClass').onclick = () => { $('#mClassCatalog').hidden = false; $('#mAddClass').hidden = true; classCatalog(); };
  if ($('#mRotate')) $('#mRotate').onclick = async (ev) => {
    ev.target.disabled = true;
    try { const r = await api(`/api/managements/${enc(name)}/rotate`, { method: 'POST' }); toast(r.message); loadManagementDetail(name); }
    catch (err) { toast(err.message, true); } finally { ev.target.disabled = false; }
  };
}

function mgmtTab(m, cc) {
  switch (state.mTab) {
    case 'controlplane': return tabControlPlane(m);
    case 'leaders': return tabLeaders(m);
    case 'webhooks': return tabWebhooks(m);
    case 'events': return tabWarnings(m);
    case 'providers': return '<div id="provUpdates"><div class="loading">Checking the releases of the providers…</div></div>';
    default: return tabOverview(m, cc);
  }
}

function tabOverview(m, cc) {
  return `<h3 class="section">Cluster API providers and prerequisites</h3>
    ${m.components.length ? `<div class="comp-grid">${m.components.map((c) => `
      <div class="comp h-${c.health}">
        <div class="comp-head">${healthIcon(c.health)}<b>${esc(c.provider || c.name)}</b><span class="tag">${esc(TYPE_LABEL[c.type] || c.type)}</span><span class="spacer" style="flex:1"></span><span class="mono">${esc(c.version || '')}</span></div>
        <div class="comp-sub">${esc(c.name)} · namespace <b>${esc(c.namespace)}</b>${c.message && c.health !== 'Healthy' ? `<div style="color:#b13e48">${condMsg(c.message)}</div>` : ''}</div>
        ${c.controllers.map((d) => `<div class="ctl">
          <div class="ctl-head">${healthIcon(d.health)}<span class="name">${esc(d.name)}</span>${bar(d.ready, d.desired)}</div>
          <div class="ctl-img mono" title="${esc(d.image)}">${esc(d.image)}</div>
          ${d.pods.map((p) => `<div class="pod"><span class="pname" title="${esc(p.name)}">${esc(p.name)}</span>${p.leader ? leaderTag : ''}<span>${esc(p.ready)}</span><span>${p.restarts} restarts</span>${p.reason ? `<span class="reason">${esc(p.reason)}</span>` : ''}<span>${age(p.created)}</span>${logsBtn(c.namespace, p.name)}</div>`).join('')}
        </div>`).join('')}
      </div>`).join('')}</div>` : '<div class="empty">No components found</div>'}
    <h3 class="section">ClusterClasses ${cc && cc.classes.length ? '<button class="btn sm" data-need="admin" id="mAddClass" style="margin-left:8px;text-transform:none;letter-spacing:0">＋ Add from the catalog</button>' : ''}</h3>
    ${cc && cc.classes.length ? `<table class="grid"><thead><tr><th>Name</th><th>Namespace</th><th>Worker classes</th><th>Variables</th></tr></thead><tbody>
      ${cc.classes.map((c) => `<tr><td><b>${esc(c.name)}</b></td><td>${esc(c.namespace)}</td><td>${c.workerClasses.map((w) => `<span class="tag">${esc(w)}</span>`).join(' ')}</td><td>${c.variables.map((v) => `<span class="tag">${esc(v.name)}${v.required ? '*' : ''}</span>`).join(' ')}</td></tr>`).join('')}</tbody></table>`
      : ''}
    <div class="cc-guide" id="mClassCatalog" ${cc && cc.classes.length ? 'hidden' : ''}></div>
    <h3 class="section">Nodes</h3>
    ${m.nodes.length ? `<table class="grid"><thead><tr><th>Node</th><th>Status</th><th>Roles</th><th>Version</th><th>Internal IP</th><th>CPU / Memory</th><th>OS / Runtime</th><th>Age</th></tr></thead><tbody>
      ${m.nodes.map((n) => `<tr><td><b>${esc(n.name)}</b></td><td>${healthBadge(n.ready ? 'Healthy' : 'Degraded')}</td><td>${esc(n.roles)}</td><td>${esc(n.version)}</td><td class="mono">${esc(n.ip || '')}</td><td title="${esc(`${n.cpu} CPU, ${n.memory}`)}">${esc(fmtCpu(n.cpu))} · ${esc(fmtMem(n.memory))}</td><td class="muted">${esc(n.os)}<br>${esc(n.runtime)}</td><td>${age(n.created)}</td></tr>`).join('')}
    </tbody></table>` : '<div class="empty">Nodes not available</div>'}`;
}

// etcd members, leader, quorum and database (management and workload clusters). withLogs: logs buttons (management).
function etcdSection(e, withLogs) {
  let html;
  if (!e) html = '<div class="empty">etcd not checked</div>';
  else if (!e.visible || !e.members.length) html = `<div class="${e.visible ? 'alert' : 'empty'}">${esc(e.message)}</div>`;
  else {
    const voting = e.members.filter((x) => !x.learner).length;
    html = `<div class="summary small">
        <div><label>Health</label><div class="val">${healthBadge(e.health)}</div></div>
        <div><label>Leader</label><div class="val">${e.leader ? `★ ${esc(e.leader)}` : '<span class="bad">NO LEADER</span>'}</div></div>
        <div><label>Healthy members</label><div class="val">${bar(e.healthy, voting)}</div></div>
        <div><label>Quorum</label><div class="val">${e.quorum} of ${voting}</div><div class="sub">fault tolerance: <b class="${e.faultTolerance <= 0 && voting > 1 ? 'bad' : ''}">${e.faultTolerance < 0 ? 'quorum lost' : `${e.faultTolerance} member(s)`}</b></div></div>
        <div><label>Version</label><div class="val">${esc(e.version || '—')}</div><div class="sub mono">cluster ${esc(e.clusterId)}</div></div>
      </div>
      <table class="grid"><thead><tr><th>Member</th><th>Status</th><th>Addresses</th><th>Database</th><th>Raft term / index</th><th>Latency</th><th></th></tr></thead><tbody>
      ${e.members.map((mb) => {
        const pct = mb.dbQuota ? Math.round((mb.dbSize / mb.dbQuota) * 100) : 0;
        const lag = e.members.reduce((x, o) => Math.max(x, o.raftIndex), 0) - mb.raftIndex;
        return `<tr class="${mb.healthy ? '' : 'row-bad'}">
          <td><b>${esc(mb.name)}</b> ${mb.isLeader ? leaderTag : ''}${mb.learner ? '<span class="tag">learner</span>' : ''}<div class="muted mono">${esc(mb.id)}</div></td>
          <td>${healthBadge(mb.healthy ? 'Healthy' : 'Degraded')}${mb.error ? `<div class="err">${esc(mb.error)}</div>` : ''}${mb.alarms.map((x) => `<div class="err">alarm ${esc(x)}</div>`).join('')}${mb.warnings.map((w) => `<div class="warn">⚠ ${esc(w)}</div>`).join('')}</td>
          <td class="mono small-text">node IP ${esc(mb.podIp || '—')}<br>client ${esc(mb.clientUrl)}<br>peer ${esc(mb.peerUrl)}</td>
          <td>${mb.reachable ? `<span class="bar"><span class="track"><span class="fill" style="width:${Math.max(pct, 1)}%;background:${pct >= 80 ? 'var(--degraded)' : pct >= 50 ? 'var(--missing)' : 'var(--healthy)'}"></span></span>${fmtBytes(mb.dbSize)}</span><div class="muted">${pct}% of ${fmtBytes(mb.dbQuota)} · ${fmtBytes(mb.dbSizeInUse)} in use${mb.dbSize > 64 * 1024 ** 2 && mb.dbSizeInUse / mb.dbSize < 0.5 ? ' · defrag recommended' : ''}</div>` : '—'}</td>
          <td>${mb.reachable ? `${mb.raftTerm} / ${mb.raftIndex}${lag > 0 ? `<div class="muted">${lag} behind</div>` : ''}` : '—'}</td>
          <td>${esc(mb.took || '—')}</td>
          <td>${withLogs && mb.pod ? logsBtn('kube-system', mb.pod) : ''}</td></tr>`;
      }).join('')}</tbody></table>
      <p class="muted small-text">Read with <code>etcdctl endpoint status / endpoint health / member list</code> run inside each etcd pod against its local endpoint, every 10 s.</p>`;
  }
  return html;
}

function tabControlPlane(m) {
  const e = m.etcd, a = m.apiServer;
  const etcd = etcdSection(e, true);
  const byNode = {};
  m.controlPlane.forEach((p) => (byNode[p.node] ||= []).push(p));
  const comps = ['etcd', 'kube-apiserver', 'kube-controller-manager', 'kube-scheduler'];
  const cp = m.controlPlane.length ? `<table class="grid cp"><thead><tr><th>Node</th>${comps.map((c) => `<th>${c}</th>`).join('')}</tr></thead><tbody>
    ${Object.entries(byNode).map(([node, pods]) => `<tr><td><b>${esc(node)}</b>${pods[0].stale ? '<div class="warn">node not ready: status may be stale</div>' : ''}</td>
      ${comps.map((c) => { const p = pods.find((x) => x.component === c); if (!p) return '<td class="muted">—</td>';
        return `<td>${healthBadge(p.ready ? 'Healthy' : p.stale ? 'Unknown' : 'Degraded')} ${p.leader ? leaderTag : ''}<div class="muted">${p.restarts} restarts · ${esc(p.version)}${p.reason ? ` · <span class="bad">${esc(p.reason)}</span>` : ''}</div>${logsBtn(p.namespace, p.pod)}</td>`; }).join('')}</tr>`).join('')}
    </tbody></table>` : '<div class="empty">No control plane pods visible (managed control plane?)</div>';
  const failed = a ? a.checks.filter((c) => !c.ok) : [];
  const api = !a ? '<div class="empty">Not checked</div>' : a.error ? `<div class="alert">${esc(a.error)}</div>` : `
    <div class="summary small">
      <div><label>/readyz</label><div class="val">${healthBadge(a.ready ? 'Healthy' : 'Degraded')}</div><div class="sub">${a.checks.length - failed.length}/${a.checks.length} checks pass</div></div>
      <div><label>Live API servers</label><div class="val">${a.instances ? bar(a.liveInstances, a.instances) : a.liveInstances}</div><div class="sub">identity leases renewed</div></div>
      <div><label>Serving certificate</label><div class="val ${a.certDaysLeft < 30 ? 'warn' : ''}">${a.certDaysLeft} days left</div><div class="sub">${esc(a.certSubject)} · issuer ${esc(a.certIssuer)} · ${a.certNotAfter ? new Date(a.certNotAfter).toLocaleString() : ''}</div></div>
    </div>
    <details class="checks"><summary>${failed.length ? `<span class="bad">${failed.length} failed check(s): ${failed.map((c) => esc(c.name)).join(', ')}</span>` : 'All readiness checks pass'} — show all</summary>
      <div class="chips">${a.checks.map((c) => `<span class="chip ${c.ok ? 'ok' : 'ko'}">${c.ok ? '✓' : '✗'} ${esc(c.name)}</span>`).join('')}</div></details>`;
  return `<h3 class="section">etcd</h3>${etcd}<h3 class="section">Control plane pods</h3>${cp}<h3 class="section">API server</h3>${api}`;
}

function tabLeaders(m) {
  if (!m.leaders.length) return '<div class="empty">No leader election lease visible</div>';
  return `<p class="muted">Each controller runs with leader election: only the leader works, the other replicas wait. A lease that is no longer renewed means the component is stopped.</p>
    <table class="grid"><thead><tr><th>Component</th><th>Status</th><th>Leader</th><th>Renewed</th><th>Leader since</th><th>Transitions</th><th>Lease</th><th></th></tr></thead><tbody>
    ${m.leaders.map((l) => `<tr class="${l.stale ? 'row-bad' : ''}"><td><b>${esc(l.component)}</b></td>
      <td>${healthBadge(l.stale ? 'Degraded' : 'Healthy', l.stale ? 'No leader' : 'Active')}</td>
      <td class="mono">${esc(l.pod || l.holder || '—')}</td><td>${l.renewed ? `${age(l.renewed)} ago` : '—'}<div class="muted">lease ${l.durationSec}s</div></td>
      <td>${l.acquired ? age(l.acquired) : '—'}</td><td>${l.transitions}</td><td class="muted">${esc(l.namespace)}/${esc(l.lease)}</td>
      <td>${l.pod ? logsBtn(podNamespace(m, l), l.pod) : ''}</td></tr>`).join('')}
    </tbody></table>`;
}
// Namespace of a leader pod: cert-manager leases live in kube-system but their pods in cert-manager.
function podNamespace(m, l) {
  for (const c of m.components) for (const d of c.controllers) if (d.pods.some((p) => p.name === l.pod)) return c.namespace;
  return l.namespace;
}

function tabWebhooks(m) {
  if (!m.webhooks.length) return '<div class="empty">No webhook served by the CAPI providers or cert-manager</div>';
  return `<p class="muted">CAPI validates and defaults its objects through these webhooks. A webhook without a ready endpoint (failurePolicy Fail) blocks every create / update of those objects.</p>
    <table class="grid"><thead><tr><th>Configuration</th><th>Status</th><th>Service</th><th>Ready endpoints</th><th>CA bundle</th><th>Failure policy</th></tr></thead><tbody>
    ${m.webhooks.map((w) => `<tr class="${w.health !== 'Healthy' ? 'row-bad' : ''}"><td><b>${esc(w.name)}</b><div class="muted">${w.kind} · ${w.count} webhook(s)</div></td>
      <td>${healthBadge(w.health)}${w.message ? `<div class="err">${esc(w.message)}</div>` : ''}</td><td class="mono">${w.services.map(esc).join('<br>')}</td>
      <td>${w.endpoints}</td><td>${w.caBundle ? '✓ injected' : '<span class="bad">✗ empty</span>'}</td><td>${esc(w.failurePolicy)}</td></tr>`).join('')}
    </tbody></table>`;
}

function tabWarnings(m) {
  if (!m.warnings.length) return '<div class="empty">No Warning event in the last hour in the CAPI, cert-manager and kube-system namespaces</div>';
  return `<table class="grid"><thead><tr><th>Last seen</th><th>Object</th><th>Reason</th><th>Message</th><th>Count</th></tr></thead><tbody>
    ${m.warnings.map((w) => `<tr><td class="muted">${age(w.last)} ago</td><td><b>${esc(w.object)}</b><div class="muted">${esc(w.namespace)} · ${esc(w.source || '')}</div></td><td><b>${esc(w.reason)}</b></td><td>${esc(w.message)}</td><td>${w.count}</td></tr>`).join('')}
    </tbody></table>`;
}

// ---------------- log viewer ----------------
const logs = { mgmt: null, cluster: null, ns: null, pod: null, container: '', tail: 500, previous: false, errorsOnly: false, filter: '', follow: false, wrap: false, data: null, timer: null };
const LOG_ERR = /(\bE\d{4} \d\d:|"level":"(error|fatal|panic)"|\blevel=(error|fatal)|\bpanic:|\bfatal\b|\berror\b|\bfailed\b)/i;
const LOG_WARN = /(\bW\d{4} \d\d:|"level":"warn|\blevel=warn|\bwarning\b)/i;

// cluster: {namespace, name} of a workload cluster (its pods, through its kubeconfig), else a management cluster pod.
function openLogs(mgmt, ns, pod, cluster = null) {
  Object.assign(logs, { mgmt, cluster, ns, pod, container: '', previous: false, data: null });
  $('#logTitle').textContent = pod;
  $('#logSub').textContent = cluster ? `${mgmt} · cluster ${cluster.namespace}/${cluster.name} · ${ns}` : `${mgmt} · ${ns}`;
  $('#logPanel').classList.add('open');
  $('#logPanel').setAttribute('aria-hidden', 'false');
  fetchLogs(true);
}
function closeLogs() {
  clearInterval(logs.timer); logs.follow = false; $('#lFollow').checked = false;
  $('#logPanel').classList.remove('open');
  $('#logPanel').setAttribute('aria-hidden', 'true');
}
async function fetchLogs(scrollEnd) {
  const body = $('#logBody');
  if (!logs.data) body.innerHTML = '<div class="loading">Loading…</div>';
  const q = `namespace=${enc(logs.ns)}&pod=${enc(logs.pod)}&container=${enc(logs.container)}&tail=${logs.tail}${logs.previous ? '&previous=1' : ''}`;
  try {
    const pod = logs.pod;
    const d = await api(logs.cluster ? `${mp(logs.mgmt)}/clusters/${enc(logs.cluster.namespace)}/${enc(logs.cluster.name)}/logs?${q}` : `/api/managements/${enc(logs.mgmt)}/logs?${q}`);
    if (pod !== logs.pod) return;
    logs.data = d;
    logs.container = d.container;
    $('#lContainer').innerHTML = d.containers.map((c) => `<option ${c === d.container ? 'selected' : ''}>${esc(c)}</option>`).join('');
    drawLogs(scrollEnd);
  } catch (e) {
    logs.data = null;
    body.innerHTML = `<div class="alert">${esc(e.message)}</div>`;
  }
}
function drawLogs(scrollEnd) {
  const body = $('#logBody');
  const atEnd = body.scrollHeight - body.scrollTop - body.clientHeight < 40;
  const f = logs.filter.toLowerCase();
  const lines = (logs.data?.text || '').split('\n').filter((l) => l);
  let errs = 0, warns = 0;
  const out = [];
  for (const raw of lines) {
    const sp = raw.indexOf(' ');
    const ts = sp > 0 && /^\d{4}-\d\d-\d\dT/.test(raw) ? raw.slice(0, sp) : '';
    const msg = ts ? raw.slice(sp + 1) : raw;
    const cls = LOG_ERR.test(msg) ? 'err' : LOG_WARN.test(msg) ? 'warn' : '';
    if (cls === 'err') errs++; else if (cls === 'warn') warns++;
    if (logs.errorsOnly && !cls) continue;
    if (f && !raw.toLowerCase().includes(f)) continue;
    let html = esc(msg);
    if (f) html = html.replace(new RegExp(esc(f).replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'gi'), (x) => `<mark>${x}</mark>`);
    out.push(`<div class="ll ${cls}">${ts ? `<span class="ts" title="${esc(ts)}">${esc(new Date(ts).toLocaleTimeString())}</span>` : ''}${html}</div>`);
  }
  body.classList.toggle('wrap', logs.wrap);
  body.innerHTML = out.length ? out.join('') : `<div class="empty">${lines.length ? 'No line matches the filter' : 'No logs'}</div>`;
  $('#logStats').innerHTML = `${out.length}/${lines.length} lines · <span class="bad">${errs} errors</span> · <span class="warnc">${warns} warnings</span>${logs.data?.truncated ? ' · truncated (4 MiB)' : ''}`;
  if (scrollEnd || (logs.follow && atEnd)) body.scrollTop = body.scrollHeight;
}
$('#logClose').onclick = closeLogs;
$('#lContainer').onchange = (ev) => { logs.container = ev.target.value; logs.data = null; fetchLogs(true); };
$('#lTail').onchange = (ev) => { logs.tail = Number(ev.target.value); fetchLogs(true); };
$('#lPrevious').onchange = (ev) => { logs.previous = ev.target.checked; logs.data = null; fetchLogs(true); };
$('#lErrors').onchange = (ev) => { logs.errorsOnly = ev.target.checked; drawLogs(true); };
$('#lWrap').onchange = (ev) => { logs.wrap = ev.target.checked; drawLogs(); };
$('#lFilter').oninput = (ev) => { logs.filter = ev.target.value; drawLogs(); };
$('#lFollow').onchange = (ev) => {
  logs.follow = ev.target.checked;
  clearInterval(logs.timer);
  if (logs.follow) { fetchLogs(true); logs.timer = setInterval(() => document.visibilityState === 'visible' && fetchLogs(), 3000); }
};
$('#lRefresh').onclick = () => fetchLogs(true);
$('#lDownload').onclick = () => {
  if (!logs.data) return;
  const a = document.createElement('a');
  a.href = URL.createObjectURL(new Blob([logs.data.text], { type: 'text/plain' }));
  a.download = `${logs.cluster ? logs.cluster.name : logs.mgmt}_${logs.pod}_${logs.container}${logs.previous ? '_previous' : ''}.log`;
  a.click();
  URL.revokeObjectURL(a.href);
};
document.addEventListener('keydown', (ev) => { if (ev.key === 'Escape' && $('#logPanel').classList.contains('open')) closeLogs(); });

// ---------------- kubectl shell (run by the hub; no system shell: "| grep" is applied here) ----------------
const sh = { mgmt: null, cluster: null, key: '', busy: false, hi: -1, history: JSON.parse(localStorage.getItem('capi.shellHistory') || '[]') };
const SHELL_ROLE = {
  viewer: 'Read: get, describe, logs, top, events, explain, auth can-i (no Secrets).',
  operator: 'Read, plus scale, rollout, cordon, uncordon, drain, label, annotate (no Secrets).',
  admin: 'Every non-interactive kubectl command: apply -f <URL>, create, delete, patch, exec, run…',
};
const SHELL_QUICK = {
  mgmt: ['get clusters -A', 'get machines -A', 'get machinedeployments -A', 'get kubeadmcontrolplanes -A', 'get providers -A', 'get pods -A', 'get events -A --sort-by=.lastTimestamp'],
  workload: ['get nodes -o wide', 'get pods -A', 'get deploy -A', 'get svc -A', 'top nodes', 'get events -A --sort-by=.lastTimestamp', 'auth can-i --list'],
};

// cluster: {namespace, name} of a workload cluster, else the management cluster itself.
function openShell(mgmt, cluster = null) {
  const key = cluster ? `${mgmt}/${cluster.namespace}/${cluster.name}` : mgmt;
  const role = state.info?.readOnlyMode ? 'viewer' : roleOn(mgmt);
  if (key !== sh.key) {
    Object.assign(sh, { mgmt, cluster, key });
    $('#shTitle').textContent = cluster ? `${cluster.namespace}/${cluster.name}` : mgmt;
    $('#shSub').textContent = cluster ? `workload cluster · on ${mgmt}` : 'management cluster';
    $('#shBody').innerHTML = `<div class="sh-note"># ${cluster ? `Workload cluster ${esc(cluster.namespace)}/${esc(cluster.name)}, through its kubeconfig` : `Management cluster ${esc(mgmt)}, with the hub's own credentials (its RBAC applies)`}.
# The hub runs each command once (30 s at most) and audits it. Only kubectl runs here (alias k): Tab completes, "| grep text" filters the output, help lists the rest.${state.info?.demo ? '\n# Demo mode: a few read commands are simulated (get nodes, get pods, get namespaces, get clusters, version).' : ''}</div>`;
  }
  const quick = SHELL_QUICK[cluster ? 'workload' : 'mgmt'];
  $('#shTools').innerHTML = `<span class="sh-role r-${role}">${esc(role)}</span><span class="muted">${esc(SHELL_ROLE[role] || SHELL_ROLE.viewer)}</span>
    <div class="sh-quick">${quick.map((q) => `<button type="button" data-q="${esc(q)}">${esc(q)}</button>`).join('')}</div>`;
  $$('#shTools [data-q]').forEach((b) => (b.onclick = () => runShell(`kubectl ${b.dataset.q}`)));
  $('#shellPanel').classList.add('open');
  $('#shellPanel').setAttribute('aria-hidden', 'false');
  setTimeout(() => $('#shInput').focus(), 250);
}
function closeShell() {
  $('#shellPanel').classList.remove('open');
  $('#shellPanel').setAttribute('aria-hidden', 'true');
}

// "get pods -A | grep -i api | grep -v Running" → the command, and the filters applied to its output here.
function parseGreps(line) {
  const parts = line.split(/\s+\|\s*/);
  const filters = parts.slice(1).map((p) => {
    const t = p.trim().match(/^grep((?:\s+-[a-zA-Z]+)*)\s+(.+)$/);
    if (!t) throw new Error(`Only "| grep [-i] [-v] [-E] text" is supported after a command (this is not a shell): ${p.trim()}`);
    const flags = t[1].replace(/[\s-]/g, ''), raw = t[2].trim().replace(/^(['"])(.*)\1$/, '$2');
    const re = new RegExp(flags.includes('E') ? raw : raw.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), flags.includes('i') ? 'i' : '');
    return { re, invert: flags.includes('v') };
  });
  return { cmd: parts[0].trim(), filters };
}

// Aliases, as in a terminal: "k" and a few usual ones; "alias name='kubectl …'" adds one (kept in this browser).
const SHELL_ALIAS_DEFAULT = { k: 'kubectl', kg: 'kubectl get', kd: 'kubectl describe', kgp: 'kubectl get pods', kgn: 'kubectl get nodes', kl: 'kubectl logs' };
sh.aliases = JSON.parse(localStorage.getItem('capi.shellAliases') || '{}');
function shellAliases() {
  const a = { ...SHELL_ALIAS_DEFAULT, ...sh.aliases };
  for (const k of Object.keys(a)) if (a[k] == null) delete a[k];
  return a;
}
function expandAlias(line) {
  const al = shellAliases();
  for (let i = 0; i < 5; i++) {
    const m = line.match(/^(\S+)([\s\S]*)$/);
    if (!m || m[1] === 'kubectl' || !(m[1] in al)) break;
    line = al[m[1]] + m[2];
  }
  return line;
}
const K_VERBS = ['get', 'describe', 'logs', 'top', 'events', 'explain', 'api-resources', 'api-versions', 'version', 'cluster-info', 'auth', 'rollout',
  'scale', 'cordon', 'uncordon', 'drain', 'label', 'annotate', 'taint', 'apply', 'create', 'delete', 'patch', 'replace', 'set', 'exec', 'run',
  'expose', 'autoscale', 'wait', 'diff', 'certificate'];
const SHELL_BUILTINS = ['kubectl', 'alias', 'unalias', 'clear', 'help'];
const SHELL_HELP = `# Type kubectl commands as in a terminal: kubectl get pods -A, or with the alias k: k get pods -A.
# Tab completes commands, resource types, names, namespaces (after -n) and flags; Tab again cycles the choices.
# "| grep [-i] [-v] [-E] text" filters the output here · ↑↓ history · clear (Ctrl+L) · Esc closes.
# alias            lists the aliases       alias kgd='kubectl get deploy -A'   adds one (kept in this browser)
# unalias kgd      removes one`;

function shellURL() {
  return sh.cluster ? `${mp(sh.mgmt)}/clusters/${enc(sh.cluster.namespace)}/${enc(sh.cluster.name)}/shell` : `${mp(sh.mgmt)}/shell`;
}

// Built-in commands of the console's terminal (not kubectl): returns the text to show, or null.
function shellBuiltin(line) {
  const [w, ...rest] = line.split(/\s+/);
  const arg = line.slice(w.length).trim();
  const save = () => localStorage.setItem('capi.shellAliases', JSON.stringify(sh.aliases));
  if (w === 'help') return SHELL_HELP;
  if (w === 'alias') {
    if (!rest.length) return Object.entries(shellAliases()).map(([k, v]) => `alias ${k}='${v}'`).join('\n');
    const m = arg.match(/^([A-Za-z_][\w-]*)=(['"]?)(.*)\2$/);
    if (!m) {
      const al = shellAliases();
      if (/^[\w-]+$/.test(arg)) return arg in al ? `alias ${arg}='${al[arg]}'` : `alias: ${arg}: not found`;
      throw new Error("usage: alias name='kubectl …'");
    }
    const [, name, , value] = m;
    if (SHELL_BUILTINS.includes(name) || K_VERBS.includes(name)) throw new Error(`alias: ${name} is a reserved word`);
    if (!/^kubectl(\s|$)/.test(expandAlias(value.trim()))) throw new Error('alias: only kubectl commands run here, the alias must start with kubectl (or another alias)');
    sh.aliases[name] = value.trim();
    save();
    return `alias ${name}='${value.trim()}'`;
  }
  if (w === 'unalias') {
    if (!rest.length) throw new Error('usage: unalias name');
    for (const n of rest) {
      if (!(n in shellAliases())) throw new Error(`unalias: ${n}: not found`);
      if (n in SHELL_ALIAS_DEFAULT) sh.aliases[n] = null; else delete sh.aliases[n];
    }
    save();
    return '';
  }
  return null;
}

async function runShell(line) {
  line = (line || '').trim();
  if (!line || sh.busy) return;
  hideSuggest();
  const body = $('#shBody');
  if (line === 'clear') { body.innerHTML = ''; $('#shInput').value = ''; return; }
  sh.history = [line, ...sh.history.filter((h) => h !== line)].slice(0, 100);
  localStorage.setItem('capi.shellHistory', JSON.stringify(sh.history));
  sh.hi = -1;
  $('#shInput').value = '';
  const expanded = expandAlias(line);
  body.insertAdjacentHTML('beforeend', `<div class="sh-cmd">$ ${esc(line)}</div>`);
  const out = document.createElement('div');
  body.appendChild(out);
  body.scrollTop = body.scrollHeight;
  try {
    const text = shellBuiltin(line);
    if (text != null) { out.innerHTML = text ? `<pre>${esc(text)}</pre>` : ''; return; }
  } catch (e) {
    out.innerHTML = `<div class="sh-err">${esc(e.message)}</div>`;
    return;
  }
  const first = expanded.split(/\s+/)[0];
  if (first !== 'kubectl' && !K_VERBS.includes(first)) {
    out.innerHTML = `<div class="sh-err">${esc(first)}: command not found. Only kubectl runs here (alias k), e.g. kubectl get pods -A · help</div>`;
    return;
  }
  const shown = expanded.replace(/^kubectl(\s+|$)/, '');
  out.innerHTML = `${expanded !== line ? `<div class="sh-meta">→ ${esc(expanded)}</div>` : ''}<div class="sh-note">running…</div>`;
  sh.busy = true;
  $('#shRun').disabled = true;
  try {
    const { cmd, filters } = parseGreps(shown);
    const { result: r, hints: found } = await api(shellURL(), { method: 'POST', body: { command: cmd } });
    let text = r.stdout || '';
    if (filters.length) {
      const lines = text.split('\n');
      const head = /^(NAME|NAMESPACE|LAST SEEN)\b/.test(lines[0] || '') ? [lines.shift()] : [];
      text = head.concat(lines.filter((l) => l && filters.every((f) => f.re.test(l) !== f.invert))).join('\n');
    }
    const hints = hintsHtml(found);
    out.innerHTML = (expanded !== line ? `<div class="sh-meta">→ ${esc(expanded)}</div>` : '') +
      (text ? `<pre>${esc(text.replace(/\n$/, ''))}</pre>` : '') + (r.stderr ? `<div class="sh-err">${esc(r.stderr.replace(/\n$/, ''))}</div>` : '') +
      `<div class="sh-meta">${r.exitCode === 0 ? '✓' : `✗ exit ${r.exitCode}`} · ${(r.durationMs / 1000).toFixed(1)} s${r.truncated ? ' · output truncated (1 MiB)' : ''}${!text && !r.stderr ? ' · no output' : ''}</div>` + hints;
    out.querySelectorAll('[data-shcmd]').forEach((el) => (el.onclick = () => { $('#shInput').value = el.dataset.shcmd; $('#shInput').focus(); }));
  } catch (e) {
    out.innerHTML = `<div class="sh-err">${esc(e.message)}</div>`;
  } finally {
    sh.busy = false;
    $('#shRun').disabled = false;
    body.scrollTop = body.scrollHeight;
    $('#shInput').focus();
  }
}

// ---- Tab completion: commands, subcommands, resource types and names (asked to the cluster), namespaces, flags ----
const K_SUBS = {
  rollout: ['status', 'history', 'restart', 'undo', 'pause', 'resume'], auth: ['can-i', 'whoami'], top: ['nodes', 'pods'],
  create: ['namespace', 'deployment', 'configmap', 'secret', 'job', 'cronjob', 'service', 'serviceaccount', 'role', 'rolebinding', 'clusterrole', 'clusterrolebinding', 'ingress', 'quota', 'priorityclass', 'poddisruptionbudget', 'token'],
  set: ['image', 'env', 'resources', 'selector', 'serviceaccount', 'subject'], certificate: ['approve', 'deny'],
};
const K_TYPE_VERBS = ['get', 'describe', 'delete', 'edit', 'label', 'annotate', 'explain', 'patch', 'scale', 'wait', 'expose', 'autoscale', 'replace'];
const K_POD_VERBS = ['logs', 'exec', 'port-forward', 'attach'];
const K_NODE_VERBS = ['cordon', 'uncordon', 'drain'];
const K_OUTPUT = ['wide', 'yaml', 'json', 'name', 'jsonpath=', 'custom-columns=', 'go-template='];
const K_VALUE_FLAGS = ['-n', '--namespace', '-o', '--output', '-l', '--selector', '-c', '--container', '-L', '--label-columns', '--field-selector', '--sort-by', '--tail', '--since', '--replicas', '--timeout'];
const K_FLAGS_COMMON = ['-n', '--namespace', '-A', '--all-namespaces', '-o', '--output', '-l', '--selector', '--field-selector', '--sort-by=', '--show-labels', '--no-headers', '-L', '-h', '--help'];
const K_FLAGS = {
  logs: ['-c', '--container', '--tail=', '--since=', '--previous', '--timestamps', '--all-containers', '--prefix'],
  delete: ['--grace-period=', '--force', '--wait=false', '--dry-run=client', '--dry-run=server'],
  scale: ['--replicas='], drain: ['--ignore-daemonsets', '--delete-emptydir-data', '--force', '--timeout=', '--disable-eviction'],
  top: ['--containers', '--sort-by=cpu', '--sort-by=memory'], apply: ['-f', '--dry-run=client', '--dry-run=server', '--server-side'],
  exec: ['-c', '--container', '--'], rollout: ['--to-revision=', '--timeout='], events: ['--for', '--types=Warning'],
  label: ['--overwrite'], annotate: ['--overwrite'],
};
const K_STATIC_TYPES = ['pods', 'nodes', 'namespaces', 'services', 'deployments', 'statefulsets', 'daemonsets', 'replicasets', 'jobs', 'cronjobs',
  'configmaps', 'secrets', 'events', 'ingresses', 'persistentvolumeclaims', 'persistentvolumes', 'serviceaccounts', 'storageclasses', 'endpoints'];
const shCache = new Map();

async function shellComplete(body) {
  const key = `${sh.key}|${JSON.stringify(body)}`;
  const c = shCache.get(key);
  if (c && Date.now() - c.t < 30000) return c.items;
  try {
    const { items } = await api(`${shellURL()}/complete`, { method: 'POST', body });
    shCache.set(key, { t: Date.now(), items });
    return items;
  } catch {
    return [];
  }
}
async function shellTypes() {
  const items = await shellComplete({ kind: 'resources' });
  return items.length ? items.map((r) => r.split('.')[0]) : K_STATIC_TYPES;
}

// What can come at the end of `before` (the text left of the cursor): {cur: the word being typed, list: async () => candidates}.
function shellContext(before) {
  const cur = before.match(/(\S*)$/)[1];
  const done = before.slice(0, before.length - cur.length);
  const pipe = done.lastIndexOf('|');
  if (pipe >= 0) return done.slice(pipe + 1).trim() ? null : { cur, list: async () => ['grep', 'grep -i', 'grep -v'] };
  let words = done.trim() ? done.trim().split(/\s+/) : [];
  if (!words.length) return { cur, list: async () => [...SHELL_BUILTINS, ...Object.keys(shellAliases())] };
  if (words[0] === 'unalias') return { cur, list: async () => Object.keys(shellAliases()) };
  if (SHELL_BUILTINS.includes(words[0]) && words[0] !== 'kubectl') return null;
  words = expandAlias(words.join(' ')).split(/\s+/);
  if (words[0] === 'kubectl') words.shift();
  else if (!K_VERBS.includes(words[0])) return null;
  let ns = '', pending = null;
  const pos = [];
  for (let i = 0; i < words.length; i++) {
    const t = words[i];
    if (K_VALUE_FLAGS.includes(t)) {
      if (i + 1 >= words.length) { pending = t; break; }
      if (t === '-n' || t === '--namespace') ns = words[i + 1];
      i++;
    } else if (t.startsWith('--namespace=')) ns = t.slice(12);
    else if (/^-n[a-z0-9]/.test(t)) ns = t.slice(2);
    else if (!t.startsWith('-')) pos.push(t);
  }
  const names = async (type, prefix = '') =>
    (await shellComplete({ kind: 'names', resource: type.toLowerCase(), namespace: ns })).map((n) => prefix + n);
  if (pending === '-n' || pending === '--namespace') return { cur, list: () => names('namespaces') };
  if (pending === '-o' || pending === '--output') return { cur, list: async () => K_OUTPUT };
  if (pending) return null;
  const verb = pos[0];
  if (cur.startsWith('-')) return { cur, list: async () => [...K_FLAGS_COMMON, ...(K_FLAGS[verb] || [])] };
  if (!verb) return { cur, list: async () => K_VERBS };
  const slash = cur.indexOf('/');
  const typed = (types) => slash > 0 ? { cur, list: () => names(cur.slice(0, slash), cur.slice(0, slash + 1)) } : { cur, list: types };
  const n = pos.length; // positional words already typed, the verb included
  if (verb === 'rollout') {
    if (n === 1) return { cur, list: async () => K_SUBS.rollout };
    if (n === 2) return typed(async () => ['deployment/', 'statefulset/', 'daemonset/', 'deployments', 'statefulsets', 'daemonsets']);
    return n === 3 && !pos[2].includes('/') ? { cur, list: () => names(pos[2]) } : null;
  }
  if (verb === 'auth') {
    if (n === 1) return { cur, list: async () => K_SUBS.auth };
    if (pos[1] === 'can-i' && n === 2) return { cur, list: async () => ['get', 'list', 'watch', 'create', 'update', 'patch', 'delete', '--list', '*'] };
    if (pos[1] === 'can-i' && n === 3) return { cur, list: shellTypes };
    return null;
  }
  if (verb === 'top') {
    if (n === 1) return { cur, list: async () => K_SUBS.top };
    return n === 2 ? { cur, list: () => names(pos[1]) } : null;
  }
  if (K_SUBS[verb]) return n === 1 ? { cur, list: async () => K_SUBS[verb] } : null;
  if (K_POD_VERBS.includes(verb)) return n === 1 ? typed(() => names('pods')) : null;
  if (K_NODE_VERBS.includes(verb) || verb === 'taint') {
    if (verb === 'taint' && n === 1) return { cur, list: async () => ['nodes'] };
    return { cur, list: () => names('nodes') };
  }
  if (K_TYPE_VERBS.includes(verb)) {
    if (n === 1) return typed(shellTypes);
    if (verb !== 'explain' && !pos[1].includes('/') && !pos[1].includes(',')) return { cur, list: () => names(pos[1]) };
  }
  return null;
}

function commonPrefix(list) {
  let p = list[0];
  for (const s of list) while (!s.startsWith(p)) p = p.slice(0, -1);
  return p;
}
function hideSuggest() {
  sh.sug = null;
  $('#shSuggest').hidden = true;
}
function showSuggest() {
  const { list, idx } = sh.sug;
  const box = $('#shSuggest');
  box.innerHTML = list.slice(0, 300).map((c, i) => `<span data-i="${i}" class="${i === idx ? 'on' : ''}">${esc(c)}</span>`).join('') +
    (list.length > 300 ? `<span class="more">… ${list.length - 300} more: type more letters</span>` : '');
  box.hidden = false;
  box.querySelector('.on')?.scrollIntoView({ block: 'nearest' });
  $$('#shSuggest [data-i]').forEach((el) => (el.onmousedown = (ev) => { ev.preventDefault(); pickSuggest(+el.dataset.i, true); }));
}
// Puts candidate i in place of the word being completed; final: add the space and close the list.
function pickSuggest(i, final) {
  const inp = $('#shInput');
  const { list, start } = sh.sug;
  const end = inp.selectionStart;
  let word = list[i];
  if (final && !/[=/]$/.test(word)) word += ' ';
  inp.value = inp.value.slice(0, start) + word + inp.value.slice(end);
  inp.selectionStart = inp.selectionEnd = start + word.length;
  if (final) hideSuggest(); else { sh.sug.idx = i; showSuggest(); }
  inp.focus();
}
async function tabComplete(back) {
  const inp = $('#shInput');
  if (sh.sug) return pickSuggest((sh.sug.idx + (back ? -1 : 1) + sh.sug.list.length) % sh.sug.list.length, false);
  const value = inp.value, at = inp.selectionStart;
  const ctx = shellContext(value.slice(0, at));
  if (!ctx) return;
  const all = await ctx.list();
  if (inp.value !== value || inp.selectionStart !== at) return; // typed meanwhile
  const list = [...new Set(all)].filter((c) => c.startsWith(ctx.cur)).sort((a, b) => a.length - b.length || a.localeCompare(b));
  if (!list.length) return;
  const start = at - ctx.cur.length;
  sh.sug = { list, start, idx: -1 };
  if (list.length === 1) return pickSuggest(0, true);
  const pre = commonPrefix(list);
  if (pre.length > ctx.cur.length) {
    inp.value = value.slice(0, start) + pre + value.slice(at);
    inp.selectionStart = inp.selectionEnd = start + pre.length;
  }
  list.sort();
  showSuggest();
}

$('#shClose').onclick = closeShell;
// A click outside the terminal hides it (its output and history stay: ›_ opens it again as it was). Not the clicks
// that open it (›_, kubectl buttons), nor those in a dialog.
document.addEventListener('mousedown', (ev) => {
  if (!$('#shellPanel').classList.contains('open')) return;
  if (ev.target.closest('#shellPanel, #modal, [data-shcmd], #aShell, #mShell, .toast')) return;
  closeShell();
});
$('#shForm').onsubmit = (ev) => { ev.preventDefault(); runShell($('#shInput').value); };
$('#shInput').oninput = hideSuggest;
$('#shInput').onblur = () => setTimeout(() => document.activeElement !== $('#shInput') && hideSuggest(), 150);
$('#shInput').onkeydown = (ev) => {
  if (ev.key === 'Tab') {
    ev.preventDefault();
    tabComplete(ev.shiftKey);
  } else if (ev.key === 'Enter' && sh.sug && sh.sug.idx >= 0) {
    ev.preventDefault();
    pickSuggest(sh.sug.idx, true);
  } else if (ev.key === 'ArrowUp' || ev.key === 'ArrowDown') {
    ev.preventDefault();
    hideSuggest();
    sh.hi = Math.max(-1, Math.min(sh.history.length - 1, sh.hi + (ev.key === 'ArrowUp' ? 1 : -1)));
    ev.target.value = sh.hi < 0 ? '' : sh.history[sh.hi];
  } else if (ev.key === 'l' && ev.ctrlKey) {
    ev.preventDefault();
    $('#shBody').innerHTML = '';
  } else if (ev.key === 'c' && ev.ctrlKey && !ev.target.value.slice(ev.target.selectionStart, ev.target.selectionEnd)) {
    ev.preventDefault();
    if (ev.target.value) $('#shBody').insertAdjacentHTML('beforeend', `<div class="sh-cmd">$ ${esc(ev.target.value)}^C</div>`);
    ev.target.value = '';
    hideSuggest();
  } else if (ev.key === 'Escape') {
    ev.stopPropagation();
    if (sh.sug) hideSuggest(); else closeShell();
  }
};

// Top bar badge: how many management clusters are healthy.
function updateHubBadge(spokes) {
  state.access = Object.fromEntries(spokes.map((sp) => [sp.name, sp.access]));
  state.envs = Object.fromEntries(spokes.map((sp) => [sp.name, sp.env]));
  gate();
  const b = $('#mgmtBadge');
  const healths = spokes.map((sp) => sp.status?.health || 'Unknown');
  const order = ['Degraded', 'Missing', 'Progressing', 'Unknown', 'Suspended', 'Healthy'];
  const worst = spokes.length ? order.find((h) => healths.includes(h)) : 'Unknown';
  const ok = healths.filter((h) => h === 'Healthy').length;
  b.hidden = false;
  b.className = `mgmt-badge h-${worst}`;
  b.innerHTML = `${healthIcon(worst)}<span class="health">Management ${ok}/${spokes.length} healthy</span>`;
  b.title = spokes.map((sp) => `${sp.name}: ${HEALTH_LABEL[sp.status?.health] || '?'}${sp.status?.problems?.length ? ` — ${sp.status.problems[0]}` : ''}`).join('\n') || 'No management cluster registered';
}
const refreshBadge = () => api('/api/managements').then(updateHubBadge).catch(() => {});
setInterval(() => document.visibilityState === 'visible' && !location.hash.startsWith('#/managements') && refreshBadge(), 30000);

// ---------------- live status ----------------
function setLive(ok) { $('#live').classList.toggle('off', !ok); }

async function loadInfo() {
  state.info = await api('/api/info');
  $('#demoBadge').hidden = !state.info.demo;
  $('#roBadge').hidden = !state.info.readOnly;
  document.body.classList.toggle('ro', !!state.info.readOnly);
  const u = state.info.user;
  const local = state.info.authMode === 'local';
  if ((state.info.authMode === 'proxy' || local) && u) {
    $('#userChip').hidden = false;
    const roleTitle = u.hubAdmin ? 'Hub administrator: every right on every environment, users and management clusters'
      : [`Default: ${u.default}`, ...Object.entries(u.envs || {}).map(([e, r]) => `${e || 'no env'}: ${r}`)].join('\n');
    const roleLabel = u.hubAdmin ? 'admin' : Object.keys(u.envs || {}).length ? `${u.default} +${Object.keys(u.envs).length} env` : u.default;
    $('#userChip').innerHTML = `<span class="who" title="${esc([u.email, ...(u.groups || [])].filter(Boolean).join('\n'))}">${esc(u.user)}</span><span class="role r-${esc(u.hubAdmin ? 'admin' : u.default)}" title="${esc(roleTitle)}">${esc(roleLabel)}</span>`
      + (local && u.sso ? '<span class="who-src" title="Signed in with single sign-on: roles from ADMIN_*, VIEWER_* and ENV_ROLES">SSO</span>' : '')
      + (local ? (u.sso ? '' : '<a href="#" id="uPw" title="Change your password">Password</a>') + '<a href="#" id="uOut">Sign out</a>'
        : state.info.logoutUrl ? `<a href="${esc(state.info.logoutUrl)}" title="Sign out">Sign out</a>` : '');
    if (local) {
      if ($('#uPw')) $('#uPw').onclick = (e) => { e.preventDefault(); openChangePassword(); };
      $('#uOut').onclick = (e) => { e.preventDefault(); signOut(); };
    }
  }
  $('#navUsers').hidden = !(local && u?.hubAdmin);
  $('#pwBanner').hidden = !(local && u?.temporary);
}

// ---------------- built-in accounts (AUTH_MODE=local) ----------------
$('#pwBannerBtn').onclick = () => openChangePassword();
async function signOut() {
  await fetch('/api/logout', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' }).catch(() => {});
  location.href = '/login?signedout=1';
}

// Shows a generated password once, with a copy button.
function showPassword(title, user, pw) {
  openModal(title, `
    <div class="alert info">Give this password to <b>${esc(user)}</b> through a safe channel. It is shown <b>only once</b>; ${esc(user)} will be asked to change it at sign-in.</div>
    <div class="secret-box"><code id="genPw">${esc(pw)}</code><button class="btn sm" id="genCopy">Copy</button></div>`,
  [{ label: 'Done', cls: 'primary' }]);
  $('#genCopy').onclick = () => navigator.clipboard.writeText(pw).then(() => toast('Copied'));
}

function openChangePassword() {
  const temp = state.info.user?.temporary;
  openModal('Change your password', `
    ${temp ? '<div class="alert info">You are using a temporary password: choose your own.</div>' : ''}
    <div class="form">
      <div class="field full"><label>Current password</label><input type="password" id="pwCur" autocomplete="current-password"></div>
      <div class="field"><label>New password</label><input type="password" id="pwNew" autocomplete="new-password"><div class="hint">At least 8 characters.</div></div>
      <div class="field"><label>Confirm</label><input type="password" id="pwNew2" autocomplete="new-password"></div>
    </div>`,
  [{ label: 'Cancel' }, { label: 'Change password', cls: 'primary', action: async () => {
    if ($('#pwNew').value !== $('#pwNew2').value) { toast('The two new passwords differ', true); return false; }
    const r = await api('/api/account/password', { method: 'POST', body: { current: $('#pwCur').value, new: $('#pwNew').value } });
    toast(`${r.message}. Your other sessions are signed out.`);
    await loadInfo();
  } }]);
}

function renderUsers() {
  setNav('users');
  setCrumbs([{ label: 'Users' }]);
  closePanel();
  $('#view').innerHTML = `
    <div class="toolbar">
      <button class="btn primary" id="uAdd">＋ Add a user</button>
      <span class="spacer"></span><span class="muted">Built-in accounts (AUTH_MODE=local) · for SSO use AUTH_MODE=proxy</span>
    </div>
    <div id="userList"><div class="loading">Loading…</div></div>`;
  $('#uAdd').onclick = openAddUser;
  state.refresh = loadUsers;
  refreshBadge(); // the environments listed in the role editor
  loadUsers();
}

const ROLE_HELP = `<div class="role-help">
  <b>admin</b><span>on an environment: everything on its clusters (create, delete, kubeconfigs, token rotation). As default role: <b>hub administrator</b> (also users and management clusters).</span>
  <b>operator</b><span>scale, upgrade, pause / resume clusters. No creation, deletion or kubeconfig.</span>
  <b>viewer</b><span>read only.</span>
  <b>none</b><span>the environment's management clusters are hidden.</span></div>`;

const roleOptions = (cur, withDefault) => (withDefault ? [['', '— default —']] : []).concat(
  [['admin', 'admin'], ['operator', 'operator'], ['viewer', 'viewer'], ['none', 'none']])
  .map(([v, l]) => `<option value="${v}" ${v === (cur ?? '') ? 'selected' : ''}>${l}</option>`).join('');

// Per-environment roles of a user: one row per known environment (+ management clusters without environment).
function envGrantsForm(envs) {
  const list = [...new Set([...knownEnvs(), ...Object.keys(envs || {}).filter(Boolean)])].sort();
  const rows = [...list, ''].map((e) => `<tr><td>${envTag(e)}</td><td><select data-env="${esc(e)}">${roleOptions(envs?.[e], true)}</select></td></tr>`).join('');
  return `<table class="envs">${rows}</table>
    <div class="hint">"default" uses the default role above. Environments come from the registered management clusters.</div>`;
}
function readEnvGrants() {
  const out = {};
  $$('#modalBody select[data-env]').forEach((sel) => { if (sel.value) out[sel.dataset.env] = sel.value; });
  return out;
}
const grantsSummary = (u) => {
  const e = Object.entries(u.envs || {}).sort();
  if (u.role === 'admin') return '<span class="muted">every environment (hub administrator)</span>';
  if (!e.length) return '<span class="muted">same everywhere</span>';
  return `<span class="env-grants">${e.map(([env, r]) => `<span class="env-grant">${envTag(env)}<span class="role-tag r-${esc(r)}">${esc(r)}</span></span>`).join('')}</span>`;
};

async function loadUsers() {
  let users;
  try { users = await api('/api/users'); } catch (e) { $('#userList').innerHTML = `<div class="alert">${esc(e.message)}</div>`; return; }
  if (!$('#userList')) return;
  const me = state.info.user?.user;
  $('#userList').innerHTML = `<table class="grid users">
    <thead><tr><th>User</th><th>Default role</th><th>Per environment</th><th>Status</th><th>Last sign-in</th><th></th></tr></thead>
    <tbody>${users.map((u) => `<tr data-user="${esc(u.username)}">
      <td><b>${esc(u.username)}</b>${u.username === me ? ' <span class="tag">you</span>' : ''}</td>
      <td><span class="role-tag r-${esc(u.role)}">${u.role === 'admin' ? 'hub admin' : esc(u.role)}</span></td>
      <td>${grantsSummary(u)}</td>
      <td>${u.disabled ? '<span class="ustate off">Disabled</span>' : u.temporary ? '<span class="ustate temp" title="Generated or set by an admin: the user is asked to change it">Temporary password</span>' : '<span class="ustate on">Active</span>'}</td>
      <td>${u.lastLogin ? `${age(u.lastLogin)} ago` : '<span class="muted">never</span>'}</td>
      <td class="row-actions">
        <button class="btn xs" data-act="roles">Roles</button>
        <button class="btn xs" data-act="reset">Reset password</button>
        ${u.username === me ? '' : `<button class="btn xs" data-act="toggle">${u.disabled ? 'Enable' : 'Disable'}</button><button class="btn xs danger" data-act="delete">Delete</button>`}
      </td></tr>`).join('')}</tbody></table>
    <p class="muted" style="margin-top:12px">Roles apply per environment (dev, recette, prd…) of the management clusters. Disabling an account or resetting its password ends its sessions; role changes apply at once.</p>`;
  $$('#userList tr[data-user]').forEach((tr) => {
    const name = tr.dataset.user;
    const user = users.find((u) => u.username === name);
    tr.querySelector('[data-act="roles"]').onclick = () => openRoles(user);
    tr.querySelector('[data-act="reset"]').onclick = () => openResetPassword(name);
    const toggle = tr.querySelector('[data-act="toggle"]');
    if (toggle) toggle.onclick = async () => {
      try { await api(`/api/users/${enc(name)}`, { method: 'PATCH', body: { disabled: !user.disabled } }); toast(`${name} ${user.disabled ? 'enabled' : 'disabled'}`); }
      catch (err) { toast(err.message, true); }
      loadUsers();
    };
    const del = tr.querySelector('[data-act="delete"]');
    if (del) del.onclick = () => openModal(`Delete ${name}?`, `<div class="alert">The account <b>${esc(name)}</b> is deleted and its sessions end immediately.</div>`,
      [{ label: 'Cancel' }, { label: 'Delete', cls: 'danger solid', action: async () => {
        const r = await api(`/api/users/${enc(name)}`, { method: 'DELETE' }); toast(r.message); loadUsers();
      } }]);
  });
}

function rolesFields(role, envs) {
  return `<div class="field full"><label>Default role (every environment)</label><select id="uRole">${roleOptions(role || 'viewer')}</select></div>
    <div class="field full" id="uEnvsF"><label>Per environment</label>${envGrantsForm(envs)}</div>
    <div class="field full">${ROLE_HELP}</div>`;
}
function wireRoles() {
  const sync = () => { $('#uEnvsF').hidden = $('#uRole').value === 'admin'; };
  $('#uRole').onchange = sync;
  sync();
}

function openRoles(u) {
  openModal(`Roles of ${u.username}`, `<div class="form">${rolesFields(u.role, u.envs)}</div>`,
  [{ label: 'Cancel' }, { label: 'Save', cls: 'primary', action: async () => {
    const role = $('#uRole').value;
    await api(`/api/users/${enc(u.username)}`, { method: 'PATCH', body: { role, envs: role === 'admin' ? {} : readEnvGrants() } });
    toast(`Roles of ${u.username} saved`);
    loadUsers();
    if (u.username === state.info.user?.user) { await loadInfo(); await refreshBadge(); route(); }
  } }]);
  wireRoles();
}

function passwordChoice(id) {
  return `<div class="field full"><label>Password</label>
      <label class="inline"><input type="radio" name="${id}" value="gen" checked> Generate a strong password (shown once)</label>
      <label class="inline"><input type="radio" name="${id}" value="set"> Set it myself</label>
      <input type="password" id="${id}Val" placeholder="At least 8 characters" autocomplete="new-password" hidden>
      <div class="hint">Either way the password is temporary: the user is asked to change it.</div></div>`;
}
function wirePasswordChoice(id) {
  $$(`input[name="${id}"]`).forEach((r) => (r.onchange = () => { $(`#${id}Val`).hidden = r.value !== 'set' || !r.checked; if (!$(`#${id}Val`).hidden) $(`#${id}Val`).focus(); }));
  return () => ($(`input[name="${id}"]:checked`).value === 'set' ? $(`#${id}Val`).value : '');
}

function openAddUser() {
  openModal('Add a user', `
    <div class="form">
      <div class="field full"><label>User name</label><input id="nuName" placeholder="jane.doe or jane@company.com" autocomplete="off"><div class="hint">Lowercase letters, digits and . _ @ -</div></div>
      ${rolesFields('viewer', {})}
      ${passwordChoice('nuPw')}
    </div>`,
  [{ label: 'Cancel' }, { label: 'Add user', cls: 'primary', action: async () => {
    const role = $('#uRole').value;
    const r = await api('/api/users', { method: 'POST', body: { username: $('#nuName').value, role, envs: role === 'admin' ? {} : readEnvGrants(), password: pw() } });
    loadUsers();
    if (r.password) { setTimeout(() => showPassword('User created', r.user.username, r.password), 0); return; }
    toast(r.message);
  } }]);
  wireRoles();
  const pw = wirePasswordChoice('nuPw');
}

function openResetPassword(name) {
  openModal(`Reset the password of ${name}`, `
    <div class="alert info">The current sessions of <b>${esc(name)}</b> end immediately.</div>
    <div class="form">${passwordChoice('rpPw')}</div>`,
  [{ label: 'Cancel' }, { label: 'Reset password', cls: 'primary', action: async () => {
    const r = await api(`/api/users/${enc(name)}/password`, { method: 'POST', body: { password: pw() } });
    loadUsers();
    if (name === state.info.user?.user) { location.href = '/login'; return; }
    if (r.password) { setTimeout(() => showPassword('Password reset', name, r.password), 0); return; }
    toast(r.message);
  } }]);
  const pw = wirePasswordChoice('rpPw');
}

// ---------------- router ----------------
function route() {
  clearInterval(state.pageTimer);
  if (!location.hash.startsWith('#/managements/')) closeLogs();
  const h = location.hash || '#/clusters';
  let m = h.match(/^#\/managements\/([^/]+)$/);
  if (m) return renderManagementDetail(decodeURIComponent(m[1]));
  if (h.startsWith('#/users') && state.info.authMode === 'local' && state.info.user?.hubAdmin) return renderUsers();
  if (h.startsWith('#/audit')) return renderAudit();
  if (h.startsWith('#/schedule')) return renderSchedule();
  if (h.startsWith('#/managements') || h.startsWith('#/management') || h.startsWith('#/settings')) return renderManagements();
  m = h.match(/^#\/m\/([^/]+)\/clusters\/([^/]+)\/([^/]+)/);
  if (m) return renderDetail(decodeURIComponent(m[1]), decodeURIComponent(m[2]), decodeURIComponent(m[3]));
  if (h.startsWith('#/new')) {
    if (!$('#tiles')) renderList();
    history.replaceState(null, '', '#/clusters');
    return openCreate();
  }
  renderList();
}
window.addEventListener('hashchange', route);

// Real time: the server watches CAPI objects and sends a signal on every change.
let refreshTimer = null;
function scheduleRefresh() {
  clearTimeout(refreshTimer);
  refreshTimer = setTimeout(() => { if (document.visibilityState === 'visible') state.refresh?.(); }, 150);
}
const stream = new EventSource('/api/stream');
stream.onopen = () => setLive(true);
stream.onmessage = scheduleRefresh;
stream.onerror = () => setLive(false);
document.addEventListener('visibilitychange', scheduleRefresh);
// Safety net in case the stream is cut (proxy, sleep…).
setInterval(() => { if (document.visibilityState === 'visible') state.refresh?.(); }, 30000);

loadInfo().then(() => refreshBadge()).then(() => route()).catch((e) => { $('#view').innerHTML = `<div class="alert">${esc(e.message)}</div>`; });
