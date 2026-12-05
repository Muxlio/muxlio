/* ── transcript page ──────────────────────────── */
const TPAGE_POLL_MS = 1200;
let tpageRunId = null, tpageActId = null;
let tpageAttemptId: string | undefined;
type AttemptTranscriptChunk = { seq: number; stream: string; text: string };
let tpageAttemptHistory = { after: 0, chunks: [] as AttemptTranscriptChunk[] };
let tpageAttemptRequest: AbortController | null = null;
let tpagePollTimer = null, tpagePollToken = 0;
let tpageActState = '';
let tpageLogOffset=0;
const transcriptPageLogs = new Map();
const TPAGE_LOG_FETCH_LIMIT = 200, TPAGE_LOG_FETCH_PAGES = 50, TPAGE_CHUNKS_PER_PAGE = 200;
let tpageHistory: { key: string, chunks: any[] } | null = null;

function transcriptLogURL(runId, actId, attemptId = '') {
  const filter = attemptId ? `attemptId=${encodeURIComponent(attemptId)}` : 'current=true';
  return `/v1/runs/${encodeURIComponent(runId)}/logs?activationId=${encodeURIComponent(actId)}&${filter}`;
}

async function loadTranscriptHistory(runId, actId, attemptId = '', signal?: AbortSignal) {
  const key = transcriptLogURL(runId, actId, attemptId);
  if (tpageHistory?.key === key) return tpageHistory.chunks;
  const logs = [];
  for (let page = 0, offset = 0; page < TPAGE_LOG_FETCH_PAGES; page++) {
    const d = await api(`${key}&offset=${offset}&limit=${TPAGE_LOG_FETCH_LIMIT}`, { signal });
    if (signal?.aborted) return [];
    const pageLogs = d.logs || [];
    // Older coordinators ignore the attempt filter and return step-wide chunks.
    if (attemptId && pageLogs.some(chunk => chunk.attemptId !== attemptId)) return null;
    logs.push(...pageLogs);
    if (!d.hasMore) break;
    offset = d.nextOffset ?? offset + (d.logs || []).length;
  }
  const chunks = transcriptChunks(logs);
  tpageHistory = { key, chunks };
  return chunks;
}

async function loadAttemptTranscript(runId: string, actId: string, attemptId: string, signal: AbortSignal) {
  const history = tpageAttemptHistory;
  const query = new URLSearchParams({ subjectId: attemptId, limit: String(TPAGE_LOG_FETCH_LIMIT) });
  while (true) {
    query.set('after', String(history.after));
    const page = await api(`/v1/runs/${encodeURIComponent(runId)}/events?${query}`, { signal });
    if (signal.aborted) return [];
    for (const event of page.events || []) {
      const payload = event.payload;
      if (event.type === 'execution.progress' && event.subjectId === attemptId &&
          payload?.attemptId === attemptId && payload.activationId === actId && typeof payload.text === 'string') {
        history.chunks.push({ seq: event.seq, stream: payload.stream, text: payload.text });
      }
    }
    // Older coordinators return the unfiltered run event stream.
    if (page.nextAfter > history.after) history.after = page.nextAfter;
    else if (page.hasMore) throw Error('Transcript event cursor did not advance.');
    if (!page.hasMore) return transcriptChunks(history.chunks);
  }
}

function stopTranscriptPage() {
  if (tpagePollTimer) { clearTimeout(tpagePollTimer); tpagePollTimer = null; }
  tpageAttemptRequest?.abort();
  tpageAttemptRequest = null;
  tpagePollToken++;
}

function updateTranscriptPageBody(text, live) {
  const el = (document.getElementById('transcriptPageBody') as UIElement);
  if (!el) return;
  const wrap = el.closest<UIElement>('.transcript-body-wrap');
  const atBottom = wrap ? wrap.scrollHeight - wrap.scrollTop - wrap.clientHeight < 80 : false;
  if (!text) {
    if (live) {
      el.textContent = 'Waiting for agent output…';
      el.classList.add('waiting');
    } else {
      el.textContent = 'No transcript recorded.';
      el.classList.remove('waiting');
    }
  } else {
    el.innerHTML = renderMarkdown(text);
    el.classList.remove('waiting');
  }
  if (live && atBottom && wrap) wrap.scrollTop = wrap.scrollHeight;
}

function renderTranscriptMeta(runId, act, attempt) {
  const meta = (document.getElementById('transcriptMeta') as UIElement);
  if (!meta) return;
  if (!act) { meta.innerHTML = renderPlaceholder("Loading…", "inspector-placeholder"); return; }
  const executor = tpageAttemptId
    ? attempt?.executor || '—'
    : (attempt && attempt.state !== 'queued' ? attempt.executor : '') || act.executorHint || act.executor || '—';
  const attemptState = attempt?.state || '—';
  meta.innerHTML = renderExecutionMetadata({runId,nodeId:act.nodeId,state:act.state,stateTone:stateClass(act.state)||'',executor,className:'transcript-meta-kv',attempt:attempt?{retryNumber:attempt.retryNumber,tone:stateClass(attemptState)||'',label:attemptState}:undefined});
  const desc = (document.getElementById('transcriptDesc') as UIElement);
  if (desc) desc.textContent = tpageAttemptId && attempt
    ? `${act.nodeId} · Attempt ${attempt.retryNumber} · ${attemptState}`
    : `${act.nodeId} · ${act.state}`;
  const back = (document.getElementById('transcriptBackLink') as UIElement);
  if (back) { back.href = `/runs/${encodeURIComponent(runId)}`; back.textContent = '← Back to run'; }
}

function scheduleTranscriptPagePoll(runId, actId) {
  stopTranscriptPage();
  const token = ++tpagePollToken;
  const attemptId = tpageAttemptId;
  const request = attemptId ? new AbortController() : null;
  tpageAttemptRequest = request;
  let statePollCount = 0;
  async function tick() {
    if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
    try {
      const streaming = tpageActState === 'running';
      let text, pageCount = 1;
      if (attemptId && request) {
        if (streaming) tpageHistory = null;
        const logs = await loadTranscriptHistory(runId, actId, attemptId, request.signal);
        const chunks = logs === null
          ? await loadAttemptTranscript(runId, actId, attemptId, request.signal)
          : logs.map(chunk => ({ text: decodeLogData(chunk.data) }));
        if (token !== tpagePollToken) return;
        pageCount = Math.max(1, Math.ceil(chunks.length / TPAGE_CHUNKS_PER_PAGE));
        tpageLogOffset = Math.min(tpageLogOffset, pageCount - 1);
        const pageChunks = streaming
          ? chunks.slice(-TPAGE_CHUNKS_PER_PAGE)
          : chunks.slice(tpageLogOffset * TPAGE_CHUNKS_PER_PAGE, (tpageLogOffset + 1) * TPAGE_CHUNKS_PER_PAGE);
        text = pageChunks.map(chunk => chunk.text).join('');
      } else if (streaming) {
        tpageHistory = null;
        const d = await api(transcriptLogURL(runId, actId));
        if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
        text = mergeActivationLogs(actId, d.logs || []);
      } else {
        const chunks = await loadTranscriptHistory(runId, actId);
        if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
        pageCount = Math.max(1, Math.ceil(chunks.length / TPAGE_CHUNKS_PER_PAGE));
        tpageLogOffset = Math.min(tpageLogOffset, pageCount - 1);
        text = chunks.slice(tpageLogOffset * TPAGE_CHUNKS_PER_PAGE, (tpageLogOffset + 1) * TPAGE_CHUNKS_PER_PAGE).map(chunk => decodeLogData(chunk.data)).join('');
      }
      const pager=(document.getElementById('transcriptPager') as UIElement);
      if(pager){
        pager.innerHTML=streaming||pageCount<=1?'':renderPagination({label:'Transcript pages',summary:`Page ${tpageLogOffset+1} of ${pageCount}`,previous:{attributes:{'data-transcript-page':-1},disabled:tpageLogOffset===0},next:{attributes:{'data-transcript-page':1},disabled:tpageLogOffset>=pageCount-1}});
        if(!streaming)pager.querySelectorAll<UIElement>('[data-transcript-page]').forEach(button=>button.onclick=()=>{tpageLogOffset=Math.max(0,tpageLogOffset+Number(button.dataset.transcriptPage));scheduleTranscriptPagePoll(runId,actId);});
      }
      transcriptPageLogs.set(`${runId}:${actId}`, text);
      updateTranscriptPageBody(text, tpageActState === 'running');
    } catch (err) {
      if (attemptId && token === tpagePollToken) {
        const body = document.getElementById('transcriptPageBody');
        if (body) body.innerHTML = renderNotice(`Unable to load transcript: ${err.message??''}`, {error:true});
      }
    }
    if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
    // Re-check the selected execution so completed transcripts switch to history.
    statePollCount++;
    if (statePollCount % 5 === 0) {
      try {
        const act = attemptId
          ? await api(`/v1/runs/${encodeURIComponent(runId)}/attempts/${encodeURIComponent(attemptId)}`)
          : await api(`/v1/runs/${encodeURIComponent(runId)}/activations/${encodeURIComponent(actId)}`);
        if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
        if (act) {
          const wasRunning = tpageActState === 'running';
          tpageActState = act.state || tpageActState;
          // A poll that began as streaming hides the history pager. Fetch once
          // more in paged mode after completion so the terminal view can expose it.
          if (wasRunning && tpageActState !== 'running') {
            scheduleTranscriptPagePoll(runId, actId);
            return;
          }
        }
      } catch {}
    }
    if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId) return;
    // Only continue polling while the activation is still running.
    if (tpageActState === 'running') {
      tpagePollTimer = setTimeout(tick, TPAGE_POLL_MS);
    }
  }
  tick();
}

async function refreshTranscriptState(runId, actId) {
  if (!runId || !actId) return;
  const attemptId = tpageAttemptId;
  const token = tpagePollToken;
  try {
    const [graphData, attemptsData] = await Promise.all([
      api(`/v1/runs/${encodeURIComponent(runId)}/activations/${encodeURIComponent(actId)}`),
      attemptId
        ? api(`/v1/runs/${encodeURIComponent(runId)}/attempts/${encodeURIComponent(attemptId)}`).then(attempt => ({ attempts: [attempt] }))
        : api(`/v1/runs/${encodeURIComponent(runId)}/attempts?activationId=${encodeURIComponent(actId)}&offset=0&limit=50&details=false`).catch(() => ({ attempts: [] })),
    ]);
    if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId || tpageAttemptId !== attemptId) return;
    const act = graphData;
    if (!act) return;
    const attempts = (attemptsData.attempts || []).filter(a => a.activationId === actId && (attemptId || a.state !== 'queued'))
      .sort((a, b) => (b.retryNumber || 0) - (a.retryNumber || 0));
    const latestAttempt = attempts[0] || null;
    if (attemptId && !latestAttempt) throw Error('Attempt does not belong to this step.');
    tpageActState = (attemptId ? latestAttempt?.state : act.state) || '';
    renderTranscriptMeta(runId, act, latestAttempt);
    // Show cached text while polling loads fresh content
    const cached = transcriptPageLogs.get(`${runId}:${actId}`) || (!tpageAttemptId && activationTranscripts.get(actId)?.agent) || '';
    updateTranscriptPageBody(cached, tpageActState === 'running');
    scheduleTranscriptPagePoll(runId, actId);
  } catch (err) {
    if (token !== tpagePollToken || tpageRunId !== runId || tpageActId !== actId || tpageAttemptId !== attemptId) return;
    const meta = (document.getElementById('transcriptMeta') as UIElement);
    if (meta) meta.innerHTML = renderNotice(`Unable to load transcript: ${err.message??''}`, {error:true});
  }
}

async function loadTranscriptPage(runId, actId, attemptId?: string) {
  stopTranscriptPage();
  tpageRunId = runId;
  tpageActId = actId;
  tpageAttemptId = attemptId;
  tpageAttemptHistory = { after: 0, chunks: [] };
  tpageLogOffset=0;tpageHistory=null;activationTranscripts.clear();transcriptPageLogs.clear();
  tpageActState = '';
  const meta = (document.getElementById('transcriptMeta') as UIElement);
  if (meta) meta.innerHTML = renderPlaceholder("Loading…", "inspector-placeholder");
  const body = (document.getElementById('transcriptPageBody') as UIElement);
  if (body) body.textContent = '';
  // Show any cached transcript immediately
  const cached = transcriptPageLogs.get(`${runId}:${actId}`) || (!tpageAttemptId && activationTranscripts.get(actId)?.agent) || '';
  if (cached) updateTranscriptPageBody(cached, false);
  await refreshTranscriptState(runId, actId);
}

(document.getElementById('refreshTranscript') as UIElement)?.addEventListener('click', () => {
  if (tpageRunId && tpageActId) { tpageHistory = null; refreshTranscriptState(tpageRunId, tpageActId); }
});
