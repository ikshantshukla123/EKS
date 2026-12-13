/* orders-api cluster board.
   Polls /api/cluster, diffs each reading against the last, and narrates what
   changed. No framework and no CDN: the whole board ships inside the container
   image, which keeps the distroless image small and the page available even
   when the cluster has no egress. */

(() => {
  'use strict';

  const POLL_MS = 2000;
  const HISTORY = 150;          // ~5 minutes of readings
  const $ = (id) => document.getElementById(id);

  let prev = null;              // previous snapshot, for diffing
  let history = [];             // [{replicas, util, loaded}]
  let lastOk = 0;
  let joltUntil = new Map();    // pod -> timestamp, to flash a restart

  // ---------- event log ----------

  const MAX_EVENTS = 120;
  const events = [];

  function note(text, kind = 'info') {
    const now = new Date();
    events.unshift({
      time: now.toTimeString().slice(0, 8),
      text,
      kind
    });
    if (events.length > MAX_EVENTS) events.pop();
    renderLog();
  }

  function renderLog() {
    const el = $('log');
    if (!events.length) {
      el.innerHTML = '<li class="empty">Nothing has changed yet. Run a demo below and the cluster’s reaction shows up here.</li>';
      return;
    }
    el.innerHTML = events.map(e =>
      `<li><time>${e.time}</time><span class="ev-${e.kind}">${esc(e.text)}</span></li>`
    ).join('');
  }

  function esc(s) {
    return String(s).replace(/[&<>"]/g, c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' })[c]);
  }

  // ---------- diffing: this is what the log narrates ----------

  function diff(now, before) {
    if (!before || !before.available) return;

    const was = new Map(before.pods.map(p => [p.name, p]));
    const is = new Map(now.pods.map(p => [p.name, p]));

    for (const p of now.pods) {
      const old = was.get(p.name);
      if (!old) {
        note(`${short(p.name)} scheduled on ${p.node || 'a node'}${p.zone ? ' · ' + p.zone : ''}`, 'info');
        continue;
      }
      if (p.restarts > old.restarts) {
        note(`${short(p.name)} restarted by the kubelet — liveness probe failed (${p.restarts} total)`, 'bad');
        joltUntil.set(p.name, Date.now() + 1500);
      }
      if (p.ready && !old.ready) note(`${short(p.name)} passed readiness and is taking traffic`, 'up');
      if (!p.ready && old.ready && !p.deleting) note(`${short(p.name)} stopped passing readiness — pulled out of the load balancer`, 'warn');
      if (p.version !== old.version) note(`${short(p.name)} now running ${p.version}`, 'info');
    }
    for (const p of before.pods) {
      if (!is.has(p.name)) note(`${short(p.name)} removed`, 'info');
    }

    const a = before.hpa, b = now.hpa;
    if (b.present && a.present && b.desiredReplicas !== a.desiredReplicas) {
      const dir = b.desiredReplicas > a.desiredReplicas ? 'out' : 'in';
      note(`Autoscaler scaled ${dir}: ${a.desiredReplicas} → ${b.desiredReplicas} replicas (CPU ${b.current}% vs ${b.target}% target)`,
        dir === 'out' ? 'warn' : 'up');
    }

    const d = now.deployment, od = before.deployment;
    if (d.revision && od.revision && d.revision !== od.revision) {
      note(`Rollout started — revision ${od.revision} → ${d.revision}${d.changeCause ? ': ' + d.changeCause : ''}`, 'warn');
    }
    if (d.updated === d.desired && od.updated !== od.desired && d.desired > 0) {
      note(`Rollout complete — all ${d.desired} pods on revision ${d.revision}`, 'up');
    }

    if (now.loadActive && !before.loadActive) note('Load test running on every pod', 'warn');
    if (!now.loadActive && before.loadActive) note('Load test finished', 'up');
  }

  // ip-10-20-41-12.ap-south-1.compute.internal -> ip-10-20-41-12
  function shortNode(name) { return String(name || '').split('.')[0]; }

  // orders-api-7c9f8d6b4-xk2lp -> 7c9f8d6b4-xk2lp is noise; keep the suffix only.
  function short(name) {
    const parts = name.split('-');
    return parts.length > 2 ? parts.slice(-1)[0] : name;
  }

  // ---------- render ----------

  function render(s) {
    const live = s.pods.filter(p => !p.deleting);
    const ready = live.filter(p => p.ready).length;
    const max = s.hpa.present ? s.hpa.max : (s.deployment.desired || live.length);

    // The big number is the number of blocks in the strip, so the two always agree.
    $('count-ready').textContent = live.length;
    $('count-max').textContent = max;
    $('hero-sub').textContent = heroLine(s, ready, live.length, max);

    renderStrip(s, live, max);
    renderHPA(s);
    renderRollout(s);
    renderNodes(s);
    renderPods(s);

    const util = s.hpa.hasMetrics ? s.hpa.current : null;
    history.push({ replicas: live.length, util, loaded: s.loadActive });
    if (history.length > HISTORY) history.shift();
    renderChart(max, s.hpa.present ? s.hpa.target : null);

    $('btn-stop').disabled = !s.loadActive;
    $('btn-load').disabled = !!s.loadActive;
  }

  // One line of plain English for whoever is watching the screen. Ordered by
  // what matters most right now, and capped at two clauses so it stays scannable.
  function heroLine(s, ready, total, max) {
    if (!s.deployment.desired) return 'Reading the deployment…';
    const bits = [];
    if (s.deployment.updated < s.deployment.desired) bits.push('rolling update in progress');
    if (ready < total) bits.push(`${ready} ready, ${total - ready} starting or draining`);
    if (s.hpa.present && s.hpa.desiredReplicas > s.hpa.currentReplicas) bits.push('autoscaler is adding pods');
    if (s.hpa.present && s.hpa.reason === 'TooManyReplicas') bits.push(`holding at the ${max}-pod ceiling`);
    if (s.loadActive) bits.push(`load test running, ${s.loadSecsEta}s left`);
    if (!bits.length) {
      const zones = new Set(s.pods.map(p => p.zone).filter(Boolean)).size;
      return `All pods ready and taking traffic${zones > 1 ? `, spread across ${zones} availability zones` : ''}.`;
    }
    return bits.slice(0, 2).join(' — ');
  }

  function renderStrip(s, live, max) {
    const strip = $('strip');
    const slots = Math.max(max, live.length, 1);
    const order = [...live].sort((a, b) => a.name.localeCompare(b.name));
    const frag = [];

    for (let i = 0; i < slots; i++) {
      const p = order[i];
      if (!p) { frag.push('<div class="slot slot-empty"></div>'); continue; }
      const state = p.deleting ? 'terminating' : p.ready ? 'ready' : (p.ageSec < 20 ? 'starting' : 'unready');
      // CPU fill is drawn against the 250m limit, so a saturated pod fills the block.
      const pct = Math.min(100, Math.round((p.cpuMilli / 250) * 100));
      const jolt = (joltUntil.get(p.name) || 0) > Date.now() ? ' jolt' : '';
      frag.push(
        `<div class="slot slot-pod${jolt}" data-state="${state}" data-self="${p.self ? 1 : 0}" title="${esc(p.name)}">
           <div class="slot-fill"><div class="slot-cpu" style="height:${pct}%"></div></div>
           <div class="slot-label">
             <span class="slot-tag">${esc(short(p.name))}</span>
             <span class="slot-zone">${esc(p.zone || shortNode(p.node))}</span>
           </div>
         </div>`);
    }
    // Replace only when the shape changed, so the landing animation does not
    // re-fire on every poll.
    const sig = order.map(p => p.name + (p.ready ? 'r' : 'n') + (p.deleting ? 'd' : '')).join('|') + '#' + slots;
    if (strip.dataset.sig !== sig) {
      strip.dataset.sig = sig;
      strip.innerHTML = frag.join('');
    } else {
      // Same pods: just move the CPU fills.
      strip.querySelectorAll('.slot-pod').forEach((el, i) => {
        const p = order[i];
        if (!p) return;
        const fill = el.querySelector('.slot-cpu');
        if (fill) fill.style.height = Math.min(100, Math.round((p.cpuMilli / 250) * 100)) + '%';
      });
    }
  }

  function renderHPA(s) {
    const h = s.hpa;
    if (!h.present) {
      $('hpa-current').textContent = '—';
      $('hpa-note').textContent = 'No HorizontalPodAutoscaler found for this deployment.';
      return;
    }
    $('hpa-current').textContent = h.hasMetrics ? h.current : '—';
    $('hpa-target').textContent = h.target + '%';
    $('hpa-range').textContent = `${h.min}–${h.max} pods`;
    $('hpa-desired').textContent = h.desiredReplicas + ' pods';

    // Scale the bar to 2x target so crossing the line is obvious but a big
    // overshoot still reads.
    const full = Math.max(h.target * 2, 100);
    const fill = $('hpa-fill');
    fill.style.width = Math.min(100, ((h.hasMetrics ? h.current : 0) / full) * 100) + '%';
    fill.classList.toggle('over', h.hasMetrics && h.current > h.target);
    $('hpa-target-mark').style.left = Math.min(100, (h.target / full) * 100) + '%';

    $('hpa-note').textContent = !h.hasMetrics
      ? 'Waiting for metrics-server to report CPU — this takes a minute after a deploy.'
      : h.reason === 'TooManyReplicas'
        ? `At the ${h.max}-pod ceiling. Raising maxReplicas is what lets it go further.`
        : h.current > h.target
          ? 'Above target, so the autoscaler is adding pods.'
          : 'Below target. Replicas hold, then scale in after the stabilisation window.';
  }

  function renderRollout(s) {
    const d = s.deployment;
    $('ro-rev').textContent = d.revision ? '#' + d.revision : '—';
    $('ro-updated').textContent = `${d.updated} / ${d.desired}`;
    $('ro-avail').textContent = `${d.available} / ${d.desired}`;
    $('ro-strategy').textContent = d.strategy
      ? `${d.strategy} · surge ${d.maxSurge} · unavailable ${d.maxUnavailable}`
      : '—';
    $('ro-cause').textContent = d.changeCause || 'No change-cause recorded for this revision.';
  }

  function renderNodes(s) {
    const el = $('nodes');
    if (!s.nodes.length) {
      el.innerHTML = '<li class="empty">Node details need cluster-level read access.</li>';
      return;
    }
    el.innerHTML = [...s.nodes]
      .sort((a, b) => (a.zone || '').localeCompare(b.zone || ''))
      .map(n => `<li>
          <span class="dot${n.ready ? '' : ' down'}"></span>
          <span class="nn" title="${esc(n.name)}">${esc(shortNode(n.name))}</span>
          <span class="nz">${esc(n.zone || '')} · ${n.pods} pod${n.pods === 1 ? '' : 's'}</span>
        </li>`).join('');
  }

  function renderPods(s) {
    const rows = [...s.pods].sort((a, b) => a.name.localeCompare(b.name)).map(p => {
      const state = p.deleting ? 'Terminating'
        : p.ready ? 'Ready'
          : p.reason || p.phase;
      const cls = p.deleting ? 'muted' : p.ready ? 'ok' : 'warn';
      return `<tr data-dim="${p.deleting ? 1 : 0}">
        <td class="pod-name ${p.self ? 'is-self' : ''}">${esc(short(p.name))}${p.self ? ' ·' : ''}</td>
        <td class="muted">${esc(shortNode(p.node))}</td>
        <td>${esc(p.zone || '—')}</td>
        <td>${esc(p.version || '—')}</td>
        <td class="num">${p.cpuMilli ? p.cpuMilli + 'm' : '—'}</td>
        <td class="num">${p.memMiB ? p.memMiB + 'Mi' : '—'}</td>
        <td class="num ${p.restarts ? 'bad' : 'muted'}">${p.restarts}</td>
        <td class="num muted">${age(p.ageSec)}</td>
        <td class="${cls}">${esc(state)}</td>
      </tr>`;
    });
    $('pod-rows').innerHTML = rows.join('') ||
      '<tr><td colspan="9" class="muted">No pods match app=orders-api.</td></tr>';
  }

  function age(sec) {
    if (sec < 60) return sec + 's';
    if (sec < 3600) return Math.floor(sec / 60) + 'm';
    if (sec < 86400) return Math.floor(sec / 3600) + 'h';
    return Math.floor(sec / 86400) + 'd';
  }

  // ---------- timeline ----------

  function renderChart(maxReplicas, target) {
    const W = 900, H = 150, pad = 8;
    const n = history.length;
    if (n < 2) { $('chart').innerHTML = ''; return; }

    // Until there is a minute of history the line grows from the left; after
    // that it always spans the full width and scrolls.
    const span = Math.max(n - 1, 29);
    const x = i => pad + (i / span) * (W - pad * 2);
    const repTop = Math.max(maxReplicas, 1);
    const yRep = v => H - pad - (v / repTop) * (H - pad * 2);
    const utilTop = Math.max(200, target ? target * 2 : 100,
      ...history.map(h => h.util || 0));
    const yUtil = v => H - pad - (v / utilTop) * (H - pad * 2);

    // Replicas: a step line, because replica count is discrete.
    let rep = `M ${x(0)} ${yRep(history[0].replicas)}`;
    for (let i = 1; i < n; i++) {
      rep += ` L ${x(i)} ${yRep(history[i - 1].replicas)} L ${x(i)} ${yRep(history[i].replicas)}`;
    }

    let util = '', open = false;
    for (let i = 0; i < n; i++) {
      const v = history[i].util;
      if (v === null || v === undefined) { open = false; continue; }
      util += `${open ? ' L' : ' M'} ${x(i)} ${yUtil(v)}`;
      open = true;
    }

    const targetY = target ? yUtil(target) : null;
    const loadBands = [];
    let bandStart = null;
    for (let i = 0; i <= n; i++) {
      const on = i < n && history[i].loaded;
      if (on && bandStart === null) bandStart = i;
      if (!on && bandStart !== null) {
        loadBands.push(`<rect x="${x(bandStart)}" y="${pad}" width="${Math.max(1, x(i) - x(bandStart))}" height="${H - pad * 2}" fill="#f2b134" opacity="0.07"/>`);
        bandStart = null;
      }
    }

    $('chart').innerHTML = `
      ${loadBands.join('')}
      ${targetY !== null ? `<line x1="${pad}" y1="${targetY}" x2="${W - pad}" y2="${targetY}" stroke="#54666f" stroke-width="1" stroke-dasharray="3 3"/>` : ''}
      <path d="${rep}" fill="none" stroke="#4fd1a5" stroke-width="2" vector-effect="non-scaling-stroke"/>
      ${util ? `<path d="${util}" fill="none" stroke="#f2b134" stroke-width="1.5" vector-effect="non-scaling-stroke"/>` : ''}
    `;
  }

  // ---------- polling ----------

  async function tick() {
    try {
      const [snap, info] = await Promise.all([
        fetch('/api/cluster', { cache: 'no-store' }).then(r => r.json()),
        fetch('/api/info', { cache: 'no-store' }).then(r => r.json()).catch(() => null)
      ]);

      if (info) {
        $('chip-version').textContent = info.version;
        $('foot-pod').textContent = info.pod;
      }

      if (!snap.available) {
        $('hero-sub').textContent = snap.note
          ? `Cluster data unavailable: ${snap.note}`
          : 'Cluster data unavailable.';
        $('foot-note').textContent = 'Running outside Kubernetes — probes and /api/info still work.';
        markFresh(true);
        return;
      }

      $('rail-meta').textContent = `namespace ${snap.namespace} · ${snap.nodes.length} node${snap.nodes.length === 1 ? '' : 's'}`;
      diff(snap, prev);
      render(snap);
      prev = snap;
      lastOk = Date.now();
      markFresh(true);
    } catch (err) {
      markFresh(false);
    }
  }

  function markFresh(ok) {
    const pulse = $('pulse'), fresh = $('freshness');
    if (!ok) {
      pulse.classList.add('stale');
      fresh.textContent = 'reconnecting';
      return;
    }
    pulse.classList.remove('stale');
    fresh.textContent = 'live · 2s';
  }

  // ---------- controls ----------

  async function post(url, label) {
    const out = $('ctl-result');
    out.textContent = label + '…';
    try {
      const r = await fetch(url, { method: 'POST', cache: 'no-store' });
      const body = await r.json().catch(() => ({}));
      if (!r.ok) throw new Error(body.error || r.statusText);
      return body;
    } catch (e) {
      out.textContent = `${label} failed: ${e.message}`;
      return null;
    }
  }

  $('btn-load').addEventListener('click', async () => {
    const r = await post('/api/load/start?seconds=180', 'Starting load');
    if (r) {
      $('ctl-result').textContent =
        `Load running for ${r.seconds}s, coordinated by ${short(r.coordinator)}. Watch the autoscaler panel — CPU climbs first, replicas follow about 15 seconds later.`;
      note('Load test requested from the dashboard', 'warn');
    }
  });

  $('btn-stop').addEventListener('click', async () => {
    const r = await post('/api/load/stop', 'Stopping load');
    if (r) $('ctl-result').textContent = 'Load stopped. Scale-in waits out the autoscaler’s stabilisation window first.';
  });

  $('btn-kill').addEventListener('click', async () => {
    const r = await post('/api/demo/restart', 'Breaking health check');
    if (r) {
      $('ctl-result').textContent =
        `Health check broken on ${short(r.target)}. The kubelet needs 3 consecutive failures, so the restart lands in roughly 30 seconds.`;
      note(`Health check broken on ${short(r.target)} — waiting for the kubelet`, 'warn');
    }
  });

  renderLog();
  tick();
  setInterval(tick, POLL_MS);
})();
