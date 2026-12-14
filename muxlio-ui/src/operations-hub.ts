// Operational screens consume coordinator contracts; executor names are opaque.
const hubState: Record<string, any>={operationOffset:0,automation:'schedules',retentionOffset:0,reportOffset:0,report:null,comparison:null,comparisonOffset:0};
const hubPages=new Map(),hubRequests=new Map();
const revisionViews=new Map(),revisionAvailability=new Map();
const hubID=value=>encodeURIComponent(value);
const hubRun=id=>id?renderViewTemplate("operations-hub/hub-run-a", [viewValue(hubID(id)), viewValue(esc(id))]):'Unavailable';
const hubButton=(action,label,attributes='')=>renderViewTemplate("operations-hub/hub-button-btn", [viewValue(action), viewValue(attributes), viewValue(label)]);
function hubSet(id,html){const el=(document.getElementById(id) as UIElement);if(el)replaceHTMLPreservingDetails(el,html)}
function hubTable(headers,rows,empty='No records'){return renderDataTable(headers,rows.map(componentBody),{operational:true,emptyTitle:empty})}
function hubMetric(label,value,note=''){return renderMetricCard(label,value,note)}
function hubPager(key,offset,more){return renderPagination({label:key+' pages',summary:`Page ${Math.floor(offset/50)+1}`,previous:{attributes:{'data-hub-page':key,'data-offset':Math.max(0,offset-50)},disabled:offset===0},next:{attributes:{'data-hub-page':key,'data-offset':offset+50},disabled:!more}})}
function hubClientPage(key,items,render,offset=0){hubPages.set(key,{items,render,offset});return renderViewTemplate("operations-hub/hub-client-page-div", [viewValue(esc(key)), viewValue(render(items.slice(offset,offset+50))+hubPager(key,offset,offset+50<items.length))])}
function hubStatus(value){return renderStatusBadge(stateClass(value)||'queued', value||'Unavailable')}
function hubPostJSON(path: string, body: string) {
  return api(path, {method: "POST", headers: {"Content-Type": "application/json"}, body});
}
function hubPatchJSON(path: string, body: string) {
  return api(path, {method: "PATCH", headers: {"Content-Type": "application/json"}, body});
}
function hubPost(path, body) {
  return hubPostJSON(path, JSON.stringify(body));
}
async function hubRead(id,work){const n=(hubRequests.get(id)||0)+1;hubRequests.set(id,n);const isCurrent=()=>hubRequests.get(id)===n;try{const html=await work(isCurrent);if(isCurrent())hubSet(id,html)}catch(err){if(isCurrent()&&err.name!=='AbortError')hubSet(id,renderNotice(err.message, {error:true}))}}
function hubJSON(value,label){try{return JSON.parse(value)}catch{throw Error(`${label} must be valid JSON.`)}}
function hubField(label,name,type='text',value='',extra=''){return renderInputField(label,name,type,value,componentBody(extra))}
function hubText(label,name,value='',extra=''){return renderTextField(label,name,value,componentBody(extra))}
function hubDialog(title,fields,save,submit='Save'){return openFormDialog({title,fields:componentBody(fields),onSubmit:save,submit}) as HTMLFormElement & {elements: HTMLFormControlsCollection & Record<string, HTMLInputElement>}}

function subsystemDetail(reading){
 return [
  reading.latestFailure,
  reading.cycleStartedAt?`Cycle started ${date(reading.cycleStartedAt)}`:'',
  reading.consecutiveFailures?`${reading.consecutiveFailures} consecutive failures`:'',
  reading.lastSuccessAt?`Last success ${date(reading.lastSuccessAt)}`:'No recorded success',
  reading.pendingCount!=null?`${reading.pendingCount} pending`:'',
 ].filter(Boolean).join(' · ');
}

async function loadOpsDashboard(){
 const kind=(document.getElementById('operationKind') as UIElement)?.value||'attention',offset=hubState.operationOffset;
 return hubRead('operationsList',async isCurrent=>{
  const [queue,diagnostics]=await Promise.allSettled([
   api(`/v1/operations?kind=${hubID(kind)}&offset=${offset}&limit=50`),
   api('/v1/operations?kind=subsystems'),
  ]);
  const health=diagnostics.status==='fulfilled'?diagnostics.value:null;
  const subsystems=health?.subsystems||[];
  const issueCount=subsystems.filter(s=>s.status!=='ok').length;
  const label=!health?'Unavailable':issueCount?`${issueCount} degraded`:subsystems.length?`${subsystems.length} healthy`:'No readings';
  const page=queue.status==='fulfilled'?queue.value:null;
  const counts=page?.counts||{};
  const admission=health?.admission;
  if(isCurrent()) hubSet('operationsSummary',[
   ['Needs reconciliation',counts.attention],['Queued work',counts.queue],['Detached',counts.detached],['Recovery records',counts.recovery],
  ].map(([label,n])=>hubMetric(label,n??(page?0:'Unavailable'))).join('')+
   hubMetric('Admission',admission?(admission.ready?'Ready':'Paused'):'Unavailable',admission?.reason||'')+
   hubMetric('Background subsystems',label)+
   subsystems.map(s=>hubMetric(s.name,s.status,subsystemDetail(s))).join(''));
  if (queue.status==='rejected') throw queue.reason;
  return hubTable(['Run / activation','State','Recorded reason','Recorded at',''],(page.items||[]).map(item=>renderViewTemplate("operations-hub/load-ops-dashboard-tr", [viewValue(hubRun(item.runId)), viewValue(item.activationId?renderViewTemplate("operations-hub/load-ops-dashboard-ops-id", [viewValue(esc(item.activationId))]):''), viewValue(hubStatus(item.state)), viewValue(esc(item.reason||'No additional reason recorded')), viewValue(esc(date(item.at))), viewValue(item.kind==='attention'?hubButton('resolve','Resolve',renderViewTemplate("operations-hub/load-ops-dashboard-fragment", [viewValue(esc(item.runId)), viewValue(esc(item.attemptId))])):''), viewValue(hubButton('view-run','View run',renderViewTemplate("operations-hub/load-ops-dashboard-fragment-2", [viewValue(esc(item.runId))])))])),'No records in this category')+hubPager('operations',offset,page.hasMore);
 });
}

async function resolveOperationalAttempt(run,id){
 const attempt=await api(`/v1/runs/${hubID(run)}/attempts/${hubID(id)}`);
 const form=hubDialog('Resolve uncertain execution',renderViewTemplate("operations-hub/form-ops-check", [viewValue(esc(attempt.awaitReconciliationReason||'Verify the external outcome before resolving this attempt.')), viewValue(hubText('Evidence and reason','reason','','required')), viewValue(hubText('Verified executor result JSON (for completed outcomes)','result','','data-completed-result'))]),async f=>{
  const outcome=f.elements.outcome.value,body: Record<string, any>={outcome,reason:f.elements.reason.value.trim()};if(!body.reason)throw Error('Record the evidence used for this decision.');
  if(outcome==='completed'){body.result=hubJSON(f.elements.result.value,'Verified result');if(body.result?.executionSucceeded!==true)throw Error('A completed outcome requires a verified successful executor result.');}
  await hubPost(`/v1/runs/${hubID(run)}/attempts/${hubID(id)}/resolve`,body);if(currentRoute().split('?')[0]==='/operations')await loadOpsDashboard();else if(current===run)await openRun(run);
 },'Record resolution');
 const update=()=>{const field=form.querySelector<UIElement>('[data-completed-result]');field.hidden=form.elements.outcome.value!=='completed';form.elements.result.required=!field.hidden};form.elements.outcome.onchange=update;update();
}

// Include stale workers so lost heartbeats are visible rather than disappearing.
// @ts-expect-error TS2630: classic scripts intentionally replace this shared view hook.
loadWorkers=async function(){
 return hubRead('workerRoster',async()=>{
  const data=await api('/v1/workers?includeStale=true'),workers=data.registeredWorkers||[],assignments=data.workers||[],now=Date.parse(data.serverTime)||Date.now(),windowMs=(data.heartbeatWindowSeconds||90)*1000;
  const live=w=>now-Date.parse(w.lastSeen)<=windowMs;
  const accepting=w=>live(w)&&!w.draining&&w.capacity>0;
  const active=assignments.filter(a=>Date.parse(a.leaseUntil)>now);
  const slots=workers.filter(accepting).reduce((n,w)=>n+w.capacity,0),occupied=active.filter(a=>workers.some(w=>w.workerId===a.workerId&&accepting(w))).length;
  hubSet('workerCapacitySummary',hubMetric('Live workers',workers.filter(live).length)+hubMetric('Occupied / available capacity',`${occupied} / ${slots}`,`${Math.max(0,slots-occupied)} unoccupied slots on accepting workers`)+hubMetric('Stale workers',workers.filter(w=>!live(w)).length)+hubMetric('Expired active leases',assignments.length-active.length));
  hubSet('workerList',hubTable(['Worker','Run','Activation','Lease','Generation','State'],assignments.map(a=>renderViewTemplate("operations-hub/load-workers-ops-id", [viewValue(esc(a.workerId)), viewValue(esc(a.workerId)), viewValue(hubRun(a.runId)), viewValue(esc(a.activationId)), viewValue(esc(date(a.leaseUntil))), viewValue(Date.parse(a.leaseUntil)>now?`${esc(fmtDuration(Date.parse(a.leaseUntil)-now))} remaining`:'Expired'), viewValue(esc(a.generation)), viewValue(hubStatus(a.state))])),'No active assignments'));
  return hubTable(['Worker','Health','Occupied / configured slots','Readiness and compatibility','Last heartbeat'],workers.map(w=>{
   const count=active.filter(a=>a.workerId===w.workerId).length,status=!live(w)?'stale':w.draining||w.capacity===0?'draining':count?'busy':'idle';
   const capabilities=(w.capabilities||[]).map(cap=>workerCapabilityMarkup(cap,w.workerId)).join('')||'Capabilities unavailable';
   return renderViewTemplate("operations-hub/load-workers-worker-capabilities-cell", [viewValue(hubID(w.workerId)), viewValue(esc(w.workerId)), viewValue(hubStatus(status)), viewValue(esc(count)), viewValue(esc(w.capacity)), viewValue(live(w)?renderViewTemplate("operations-hub/load-workers-meter", [viewValue(esc(Math.max(1,w.capacity))), viewValue(esc(count))]):renderViewTemplate("operations-hub/load-workers-small")), viewValue(capabilities), viewValue(esc(date(w.lastSeen))), viewValue(esc(fmtDuration(Math.max(0,now-Date.parse(w.lastSeen)))))]);
  }),'No registered workers');
 });
};

async function loadWorkerCapabilityPage(workerID,name,version=''){
 hubSet('workerCapabilityContent',renderPlaceholder("Loading capability…", "subtle"));
 return hubRead('workerCapabilityContent',async()=>{
  const data=await api('/v1/workers?includeStale=true');
  const worker=(data.registeredWorkers||[]).find(w=>w.workerId===workerID);
  if(!worker)throw Error('This worker is no longer registered.');
  const cap=(worker.capabilities||[]).find(c=>(typeof c==='string'?c:c.name)===name&&(typeof c==='string'?'':c.version||'')===version);
  if(!cap)throw Error('This capability is no longer reported by the worker.');
  return renderViewTemplate("operations-hub/load-worker-capability-page-subtle-2", [viewValue(esc(workerID))])+workerCapabilityDetailMarkup(cap,workerID).replace(renderViewTemplate("operations-hub/load-worker-capability-page-details", [viewValue(" ")]),renderViewTemplate("operations-hub/load-worker-capability-page-details-2", [viewValue(" ")]));
 });
}

const automationNames={schedules:'Schedules',triggers:'Webhooks',subscriptions:'Subscriptions',deadletters:'Dead letters'};
const scheduleWeekdays = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const scheduleOrdinals = { "1": "First", "2": "Second", "3": "Third", "4": "Fourth", "5": "Fifth", L: "Last" };

function describeSchedule(item: {
  kind: string;
  startAt?: string;
  intervalSeconds?: number;
  cron?: string;
  timezone?: string;
}) {
  if (item.kind === "once") return `One time · ${date(item.startAt)}`;
  if (item.kind === "interval") return `Every ${MuxlioFormat.duration(item.intervalSeconds, "seconds")}`;

  const [minute, hour, day, month, weekdays] = item.cron?.trim().split(/\s+/) ?? [];
  const custom = `Cron · ${item.cron} (${item.timezone})`;
  if (month !== "*" || !/^\d{1,2}$/.test(minute) || !/^\d{1,2}$/.test(hour)) return custom;
  const time = `${hour.padStart(2, "0")}:${minute.padStart(2, "0")} (${item.timezone})`;
  if (day === "*") {
    const occurrences = (weekdays ?? "").split(",").map(token =>
      /^([0-7])(?:#([1-5])|L)$/.exec(token)
    );
    const first = occurrences[0];
    if (first && occurrences.every(match => match?.[1] === first[1])) {
      const labels = [...new Set(occurrences.map(match => scheduleOrdinals[match[2] ?? "L"]))];
      const ordinals = new Intl.ListFormat("en").format(
        labels.map((label, index) => index ? label.toLowerCase() : label),
      );
      const weekday = scheduleWeekdays[Number(first[1]) % 7];
      return `${ordinals} ${weekday} of each month at ${time}`;
    }
    if (/^[0-7](?:,[0-7])*$/.test(weekdays)) {
      const names = [...new Set(weekdays.split(",").map(value => scheduleWeekdays[Number(value) % 7]))];
      return `Every ${new Intl.ListFormat("en").format(names)} at ${time}`;
    }
  }
  if (weekdays === "*") {
    if (day === "L") return `Last day of each month at ${time}`;
    if (/^\d{1,2}$/.test(day)) return `Day ${Number(day)} of each month at ${time}`;
    const step = /^(\d{1,2})\/(\d{1,2})$/.exec(day);
    if (step) {
      const every = Number(step[2]) === 1 ? "Every day" : `Every ${Number(step[2])} days`;
      return `${every} from day ${Number(step[1])} of each month at ${time}`;
    }
  }
  return custom;
}

async function loadAutomation(){
 const kind=hubState.automation;
 const title=(document.getElementById('automationTitle') as UIElement),create=(document.getElementById('createAutomation') as UIElement);if(title)title.textContent=automationNames[kind];if(create){create.hidden=kind==='deadletters';create.textContent=`Create ${kind==='schedules'?'schedule':kind==='triggers'?'webhook':'subscription'}`;}
 document.querySelectorAll<UIElement>('[data-automation-tab]').forEach(b=>b.setAttribute('aria-pressed',String(b.dataset.automationTab===kind)));
 return hubRead('automationList',async isCurrent=>{
  const offset=hubState.automationOffset||0,page=await api(kind==='deadletters'?`/v1/automation/history?kind=deadletters&offset=${offset}&limit=50`:`/v1/${kind}`),items=page[kind==='deadletters'?'records':kind]||[];
  const [namedResult,versionResult]=kind==='schedules'||kind==='triggers'?await Promise.all([api('/v1/workflows?limit=200').catch(()=>({workflows:[],unavailable:true})),api('/v1/workflow-versions').catch(()=>({workflowVersions:[]}))]):[{workflows:[]},{workflowVersions:[]}];
  const currentNamed=new Map((namedResult.workflows||[]).map((w:any)=>[w.workflowId,w]));
  const versions=versionResult.workflowVersions||[];
  if(!isCurrent())return '';
  const render=rows=>kind==='deadletters'?hubTable(['Subscription','Run','Attempts','Last failure',''],rows.map(d=>renderViewTemplate("operations-hub/render-tr", [viewValue(esc(d.subscriptionId)), viewValue(hubRun(d.runId)), viewValue(esc(d.attempts)), viewValue(esc(d.maxRetries)), viewValue(esc(d.lastError||'Unavailable')), viewValue(hubButton('requeue','Review redelivery',renderViewTemplate("operations-hub/render-fragment", [viewValue(esc(d.id))])))])),'No dead letters'):hubTable(['Name','Status',kind==='schedules'?'Next occurrence':'Target','Configuration',''],rows.map(item=>{
   const enabled=kind==='schedules'?!item.paused:item.enabled;
   const rev=`r${item.revision||1}`;
   const wsNote=kind==='schedules'&&item.workspaceId?` · workspace: ${item.workspaceId}`:'';
   const envNote=(kind==='schedules'||kind==='triggers')&&item.environmentProfile?` · env: ${item.environmentProfile}`:'';
   const managedNote=kind==='schedules'&&item.managedBy?` · managed by ${item.managedBy}`:'';
   const pinnedDigest=item.workflowDigest;
   const publishedVersion=versions.find((v:any)=>v.digest===pinnedDigest);
   const newerWorkflows=(publishedVersion?.workflows||[]).map((binding:any)=>currentNamed.get(binding.workflowId)).filter((workflow:any)=>workflow&&workflow.currentDigest!==pinnedDigest).map((workflow:any)=>workflow.workflowId);
   const versionNote=newerWorkflows.length?` · Newer named version available for ${newerWorkflows.join(', ')}; this automation remains pinned` :'';
   const config=kind==='schedules'?`${rev} · ${describeSchedule(item)} · ${item.overlap}${wsNote}${envNote}${managedNote}${versionNote}`:kind==='triggers'?`${rev} · Signature: ${item.signatureScheme} · deduplication ${MuxlioFormat.duration(item.deduplicationSeconds,'seconds')}${versionNote}`:`${rev} · ${(item.eventTypes||[]).join(', ')}`;
   const schedAttrs=kind==='schedules'?renderViewTemplate("operations-hub/schedule-row-attributes", [viewValue(kind), viewValue(esc(item.id)), viewValue(esc(item.revision||1)), viewValue(String(Boolean(item.paused))), viewValue(String(Boolean(item.archived)))]):'';
   const editButton=kind==='schedules'?hubButton('edit-schedule',item.archived?'Inspect':'Edit',renderViewTemplate("operations-hub/render-fragment-2", [viewValue(kind), viewValue(esc(item.id))])):'';
   const scheduleActions=kind==='schedules'
    ? hubButton('preview-schedule','Preview',schedAttrs)
      + (item.archived ? '' : hubButton('run-schedule-now','Run now',schedAttrs) + hubButton(enabled?'schedule-pause':'schedule-resume',enabled?'Pause':'Resume',schedAttrs) + hubButton('archive-schedule','Archive',schedAttrs))
    : (item.archived?'':hubButton('automation-toggle',enabled?'Pause':'Enable',renderViewTemplate("operations-hub/render-fragment-3", [viewValue(kind), viewValue(esc(item.id)), viewValue(!enabled)])));
   return renderViewTemplate("operations-hub/render-tr-2", [viewValue(esc(item.id)), viewValue(''), viewValue(hubStatus(item.archived?'archived':kind==='schedules'&&enabled&&!item.nextFire?'finished':enabled?'enabled':'paused')), viewValue(kind==='schedules'?esc(item.nextFire?date(item.nextFire):'No further occurrences'):kind==='triggers'?renderViewTemplate("operations-hub/render-code", [viewValue(esc(item.id))]):esc(item.target)), viewValue(esc(config)), viewValue(hubButton('automation-history','History',renderViewTemplate("operations-hub/render-fragment-2", [viewValue(kind), viewValue(esc(item.id))]))), viewValue(editButton+scheduleActions)]);
  }),`No ${automationNames[kind].toLowerCase()} configured`);
  const truncatedNote = (namedResult as any).unavailable ? renderNotice('Named workflow list unavailable; newer-version annotations may be missing.', { error: true }) : namedResult.hasMore ? renderNotice('Showing automation pins for the first 200 named workflows; older pins may be missing.') : '';
  return truncatedNote + (kind==='deadletters'?render(items)+hubPager('deadletters',offset,page.hasMore):hubClientPage(`automation-list-${kind}`,items,render));
 });
}

async function showAutomationHistory(kind,id,offset=0){
 hubState.history={kind,id,offset};
 hubSet('automationHistory',renderPlaceholder("Loading history…", "subtle"));
 return hubRead('automationHistory',async()=>{
  const data=await api(`/v1/automation/history?kind=${kind}&id=${hubID(id)}&offset=${offset}&limit=50`),rows=data.records||[];
  return renderViewTemplate("operations-hub/show-automation-history-section-head", [viewValue(esc(id))])+hubTable(['Recorded at','State','Run','Delivery / attempts','Details'],rows.map(row=>renderViewTemplate("operations-hub/show-automation-history-tr", [viewValue(esc(date(row.timestamp||row.createdAt||row.dueAt))), viewValue(hubStatus(row.state)), viewValue(hubRun(row.runId)), viewValue(esc(row.id||row.idempotencyKey||row.eventType||'—')), viewValue(row.attempts!=null?renderViewTemplate("operations-hub/show-automation-history-small", [viewValue(esc(row.attempts))]):''), viewValue(esc(row.lastError||row.reason||'—')), viewValue(row.nextAttemptAt?renderViewTemplate("operations-hub/show-automation-history-small-2", [viewValue(esc(date(row.nextAttemptAt)))]):'')])),'No delivery records')+hubPager('automation-history',offset,data.hasMore);
 });
}

function renderScheduleFields() {
  const weekdays = [1, 2, 3, 4, 5, 6, 0];
  const monthDayBounds = renderViewTemplate("operations-hub/month-day-bounds");
  return hubText("Run input JSON", "input", "{}", "required") +
    renderViewTemplate("operations-hub/create-operational-automation-label") +
    hubField("Starts no earlier than (your local time)", "startAt", "datetime-local", "", "required") +
    renderViewTemplate("operations-hub/create-operational-automation-div", [
      hubField("Repeat every", "interval", "number", "1", renderViewTemplate("operations-hub/create-operational-automation-fragment")),
      weekdays.map(day => renderViewTemplate("operations-hub/schedule-day-choice", ["weekday", String(day), scheduleWeekdays[day]])).join(""),
      weekdays.map(day => renderViewTemplate("shared/select-option", [String(day), scheduleWeekdays[day]])).join(""),
      hubField("Time of day", "calendarTime", "time", "09:00", "required"),
      hubField("Cron expression", "cron", "text", "0 * * * *", "required"),
      hubField("Timezone", "timezone", "text", Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC", "required"),
      Object.entries(scheduleOrdinals).map(([ordinal, label]) =>
        renderViewTemplate("operations-hub/schedule-day-choice", ["monthOrdinal", ordinal, label])
      ).join(""),
      hubField("Day of the month", "monthDate", "number", "1", monthDayBounds),
      hubField("Repeat every (days)", "monthStep", "number", "3", monthDayBounds),
      hubField("First day of the month to run", "monthStart", "number", "3", monthDayBounds),
    ]) +
    hubField("Maximum catch-up executions", "maxCatchUp", "number", "1", renderViewTemplate("operations-hub/create-operational-automation-fragment-2"));
}

function scheduleLocalMinute(instant: Date) {
  return new Date(instant.getTime() - instant.getTimezoneOffset() * 60_000)
    .toISOString().slice(0, 16);
}

function scheduleRequest(form: ReturnType<typeof hubDialog>, defaultStart: Date) {
  const v = form.elements;
  const mode = v.kind.value;
  const start = v.startAt.value === scheduleLocalMinute(defaultStart)
    ? defaultStart
    : new Date(v.startAt.value);
  if (!Number.isFinite(start.getTime()) || scheduleLocalMinute(start) !== v.startAt.value.slice(0, 16)) {
    throw Error("Choose a valid start time in your local timezone.");
  }
  const schedule = {
    workflowDigest: v.workflowDigest.value,
    startAt: start.toISOString(),
    overlap: v.overlap.value,
    maxCatchUp: Number(v.maxCatchUp.value),
  };
  if (mode === "once") return {...schedule, kind: "once"};
  if (mode === "interval") {
    const seconds = {seconds: 1, minutes: 60, hours: 3600, days: 86400};
    return {...schedule, kind: "interval", intervalSeconds: Number(v.interval.value) * seconds[v.unit.value]};
  }
  const timezone = v.timezone.value.trim();
  if (mode === "cron") return {...schedule, kind: "cron", cron: v.cron.value.trim(), timezone};

  const [hour, minute] = v.calendarTime.value.split(":").map(Number);
  let day = "*";
  let weekdays = "*";
  switch (mode) {
    case "weekly":
      weekdays = new FormData(form).getAll("weekday").join(",");
      if (!weekdays) throw Error("Choose at least one weekday.");
      break;
    case "monthly-weekday":
      weekdays = new FormData(form).getAll("monthOrdinal")
        .map(ordinal => `${v.monthWeekday.value}${ordinal === "L" ? "L" : "#" + ordinal}`)
        .join(",");
      if (!weekdays) throw Error("Choose at least one weekday occurrence.");
      break;
    case "monthly-date":
      day = String(Number(v.monthDate.value));
      break;
    case "monthly-step":
      day = `${Number(v.monthStart.value)}/${Number(v.monthStep.value)}`;
      break;
    case "monthly-end":
      day = "L";
      break;
  }
  return {...schedule, kind: "cron", cron: `${minute} ${hour} ${day} * ${weekdays}`, timezone};
}

function bindScheduleModeFields(form: ReturnType<typeof hubDialog>) {
  const update = () => {
    for (const fields of form.querySelectorAll<HTMLFieldSetElement>("[data-schedule-modes]")) {
      const visible = fields.dataset.scheduleModes!.split(" ").includes(form.elements.kind.value);
      fields.hidden = fields.disabled = !visible;
    }
  };
  form.elements.kind.onchange = update;
  update();
}

async function fetchExactSchedule(id: string): Promise<{ schedule: Record<string, any>; inputText: string }> {
  if (typeof uiFetch !== 'function') {
    const data = await api(`/v1/schedules/${hubID(id)}`);
    return { schedule: data, inputText: JSON.stringify(data.input ?? {}, null, 2) };
  }
  const res = await uiFetch(`/v1/schedules/${hubID(id)}`);
  const rawText = await res.text().catch(() => '');
  let data: Record<string, any> = {};
  try {
    data = rawText ? JSON.parse(rawText) : {};
  } catch {
    data = {};
  }
  if (!res.ok) {
    const text = [data.message, data.fix, data.error].filter(Boolean).join(' · ') || `HTTP ${res.status}`;
    throw Object.assign(new Error(text), { status: res.status, code: data.code });
  }
  let inputText = JSON.stringify(data.input ?? {}, null, 2);
  if (rawText && typeof MuxlioJson !== 'undefined' && typeof MuxlioJson.parseJsonForExactCopy === 'function') {
    try {
      const exact = MuxlioJson.parseJsonForExactCopy(rawText);
      inputText = exact.stringify(exact.value?.input ?? {}, 2);
    } catch {
      // Fall back to standard JSON formatting if exact parsing fails.
    }
  }
  return { schedule: data, inputText };
}

async function fetchEnvironmentProfiles(): Promise<string[] | null> {
  try {
    const data = await api('/v1/environment-profiles');
    const profiles = Array.isArray(data?.profiles) ? data.profiles : [];
    return profiles.map((p: { name?: string }) => String(p?.name || '')).filter(Boolean);
  } catch {
    return null;
  }
}

function renderEnvironmentProfileField(profiles: string[] | null, currentValue = ''): string {
  if (profiles === null) {
    return hubField('Environment profile (optional)', 'environmentProfile', 'text', currentValue);
  }
  const options = [
    renderViewTemplate('shared/select-option', ['', 'Default (none)']),
    ...profiles.map(name => renderViewTemplate('shared/select-option', [viewValue(esc(name)), viewValue(esc(name))])),
  ];
  if (currentValue && !profiles.includes(currentValue)) {
    options.push(renderViewTemplate('shared/select-option', [viewValue(esc(currentValue)), viewValue(esc(`${currentValue} (configured)`))]));
  }
  return renderViewTemplate('operations-hub/schedule-environment-profile-select', [viewValue(options.join(''))]);
}

function renderScheduleWorkflowPicker(
  versions: RegisteredWorkflowVersion[],
  pinnedDigest = '',
  pinnedWorkflowId = '',
): string {
  const list = [...versions];
  if (pinnedDigest && !list.some(v => !v.retired && v.digest === pinnedDigest)) {
    list.push({
      digest: pinnedDigest,
      name: 'Pinned version',
      createdAt: '',
      workflows: pinnedWorkflowId ? [{ workflowId: pinnedWorkflowId, current: false }] : [],
      retired: false,
    });
  }
  return renderWorkflowVersionPicker(list);
}

function renderScheduleInspectionSummary(schedule: Record<string, any>): string {
  const status = schedule.archived
    ? `archived${schedule.archivedAt ? ` (${date(schedule.archivedAt)})` : ''}`
    : schedule.paused
      ? 'paused'
      : schedule.nextFire
        ? 'enabled'
        : 'finished';
  const rows: [string, string][] = [
    ['Schedule ID', String(schedule.id || 'Unavailable')],
    ['Revision', `r${schedule.revision || 1}`],
    ['Status', status],
    ['Deployment ownership', schedule.managedBy ? `Managed by ${schedule.managedBy}` : 'Unmanaged (manual)'],
    ['Pinned workflow digest', schedule.workflowDigest || 'Unavailable'],
    ...(schedule.effectivePlanDigest && schedule.effectivePlanDigest !== schedule.workflowDigest
      ? [['Effective plan digest', schedule.effectivePlanDigest] as [string, string]]
      : []),
    ['Named workflow', schedule.workflowId || 'None (digest-pinned)'],
    ['Workspace', schedule.workspaceId || 'Default'],
    ['Environment profile', schedule.environmentProfile || 'Default'],
    ['Next execution', schedule.nextFire ? date(schedule.nextFire) : 'No further occurrences'],
    ['Recurrence', describeSchedule(schedule as any)],
    ['Timezone', schedule.timezone || (schedule.kind === 'cron' ? 'Unspecified' : 'UTC / anchor instant')],
    ['Overlap policy', schedule.overlap || 'skip'],
    ['Max catch-up', String(schedule.maxCatchUp ?? 1)],
  ];
  return renderViewTemplate('operations-hub/schedule-inspection-summary', [
    viewValue(rows.map(([label, value]) => renderDefinitionRow(label, value)).join('')),
  ]);
}

function renderSchedulePreviewOccurrences(result: Record<string, any>): string {
  if (!result || result.valid === false) {
    return renderNotice(result?.error || 'Schedule definition is invalid.', { error: true });
  }
  const occurrences = Array.isArray(result.nextOccurrences) ? result.nextOccurrences : [];
  if (!occurrences.length) {
    return renderPlaceholder('No upcoming occurrences matched within the preview window.', 'subtle');
  }
  const items = occurrences.map(ts => renderViewTemplate('markdown/blocks-li', [viewValue(esc(date(ts)))])).join('');
  return renderViewTemplate('operations-hub/schedule-preview-list', [
    viewValue(esc(`Next ${occurrences.length} occurrence${occurrences.length === 1 ? '' : 's'}:`)),
    viewValue(items),
  ]);
}

function buildScheduleRawPayload(
  form: ReturnType<typeof hubDialog>,
  defaultStart: Date,
  extra: Record<string, any> = {},
): string {
  const input = form.elements.input.value.trim();
  hubJSON(input, 'Run input');
  const workspaceId = getFormWorkspaceId(form);
  const environmentProfile = form.elements.environmentProfile?.value?.trim() || '';
  const definition = JSON.stringify({
    ...scheduleRequest(form, defaultStart),
    ...extra,
    ...(workspaceId !== undefined ? { workspaceId } : {}),
    ...(environmentProfile ? { environmentProfile } : 'environmentProfile' in extra ? {} : {}),
  });
  return `{"input":${input},${definition.slice(1)}`;
}

async function editOperationalSchedule(id: string) {
  const [{ schedule: initialSchedule, inputText }, registry, catalogResult, envProfiles] = await Promise.all([
    fetchExactSchedule(id),
    api('/v1/workflow-versions'),
    fetchWorkspaceCatalog(AbortSignal.timeout(5000)).catch((): WorkspaceCatalogResult => ({ kind: 'unavailable', message: '' })),
    fetchEnvironmentProfiles(),
  ]);
  let currentSchedule = initialSchedule;
  const versions = registry.workflowVersions || [];
  const workflow = renderScheduleWorkflowPicker(versions, currentSchedule.workflowDigest, currentSchedule.workflowId);
  if (!workflow) throw Error('Register a workflow version before editing a schedule.');
  const currentWs = currentSchedule.workspaceId || '';
  const workspaceField = renderWorkspacePickerField(catalogResult, {
    preferred: currentWs,
    currentValue: currentWs,
  });
  const envProfileField = renderEnvironmentProfileField(envProfiles, currentSchedule.environmentProfile || '');
  const summaryMarkup = renderScheduleInspectionSummary(currentSchedule);
  const ownershipMarkup = currentSchedule.archived
    ? renderNotice('This schedule is archived and cannot be modified.')
    : currentSchedule.managedBy
      ? renderViewTemplate('operations-hub/schedule-managed-warning', [
          viewValue(esc(`Managed by deployment "${currentSchedule.managedBy}". Manage definition changes via the deployment to avoid drift.`)),
        ])
      : '';
  const missedFireMarkup = currentSchedule.archived ? '' : renderViewTemplate('operations-hub/schedule-missed-fire-select');
  const previewMarkup = renderViewTemplate('operations-hub/schedule-preview-section');
  const fields = summaryMarkup + ownershipMarkup + workflow + renderScheduleFields() + workspaceField + envProfileField + missedFireMarkup + previewMarkup;
  const defaultStart = currentSchedule.startAt ? new Date(currentSchedule.startAt) : new Date(Date.now() + 60_000);
  const form = hubDialog(`${currentSchedule.archived ? 'Inspect' : 'Edit'} schedule · ${id}`, fields, async f => {
    if (currentSchedule.archived) {
      // The submit button is a Close affordance for archived schedules:
      // fields are locked, so submitting simply dismisses the inspector.
      return;
    }
    if (currentSchedule.managedBy && !f.elements.overrideManaged?.checked) {
      throw Error(`This schedule is managed by deployment "${currentSchedule.managedBy}". Check the override confirmation to apply out-of-band changes.`);
    }
    const v = f.elements;
    const missedFirePolicy = v.missedFirePolicy?.value || '';
    const extra: Record<string, any> = {
      expectedRevision: currentSchedule.revision,
      environmentProfile: v.environmentProfile?.value?.trim() || '',
    };
    if (missedFirePolicy) extra.missedFirePolicy = missedFirePolicy;
    // managedBy is server-managed deployment ownership: never send it in
    // the PATCH body (the server preserves the stored owner regardless).
    if (currentSchedule.workflowId && v.workflowDigest.value !== currentSchedule.workflowDigest) {
      extra.workflowId = '';
    }
    const rawBody = buildScheduleRawPayload(f, defaultStart, extra);
    try {
      await hubPatchJSON(`/v1/schedules/${hubID(id)}`, rawBody);
      await loadAutomation();
    } catch (err: any) {
      if (err?.code === 'MUXLIO_AUTOMATION_REVISION_CONFLICT' || err?.status === 409) {
        const reloadBtn = f.querySelector('[data-schedule-reload-btn]') as HTMLButtonElement | null;
        if (reloadBtn) reloadBtn.hidden = false;
        throw Error('Revision conflict: this schedule was modified elsewhere. Your edits are preserved. Click "Reload latest state" to refresh the revision before saving.');
      }
      throw err;
    }
  }, currentSchedule.archived ? 'Close' : 'Save');

  const populateScheduleForm = (sched: any, text: string) => {
    if (form.elements.workflowDigest && sched.workflowDigest) {
      form.elements.workflowDigest.value = sched.workflowDigest;
    }
    form.elements.input.value = text;
    form.elements.startAt.value = scheduleLocalMinute(sched.startAt ? new Date(sched.startAt) : defaultStart);
    if (form.elements.overlap && sched.overlap) form.elements.overlap.value = sched.overlap;
    if (form.elements.maxCatchUp && sched.maxCatchUp != null) form.elements.maxCatchUp.value = String(sched.maxCatchUp);
    if (form.elements.environmentProfile) form.elements.environmentProfile.value = sched.environmentProfile || '';
    if (sched.kind === 'interval' && sched.intervalSeconds) {
      form.elements.kind.value = 'interval';
      const units: [string, number][] = [['days', 86400], ['hours', 3600], ['minutes', 60], ['seconds', 1]];
      const match = units.find(([, s]) => sched.intervalSeconds % s === 0) ?? ['seconds', 1];
      form.elements.unit.value = match[0];
      form.elements.interval.value = String(sched.intervalSeconds / match[1]);
    } else if (sched.kind === 'cron') {
      form.elements.kind.value = 'cron';
      form.elements.cron.value = sched.cron || '0 * * * *';
      if (sched.timezone) form.elements.timezone.value = sched.timezone;
    } else {
      form.elements.kind.value = 'once';
    }
    bindScheduleModeFields(form);
    initWorkspacePicker(form, 'workspaceId');
  };
  populateScheduleForm(currentSchedule, inputText);

  const submitBtn = form.querySelector<HTMLButtonElement>('[type=submit]');
  const syncEditLock = () => {
    const locked = Boolean(currentSchedule.archived || (currentSchedule.managedBy && !form.elements.overrideManaged?.checked));
    const editableNames = ['workflowDigest', 'input', 'kind', 'startAt', 'interval', 'unit', 'calendarTime', 'cron', 'timezone', 'monthWeekday', 'monthDate', 'monthStep', 'monthStart', 'overlap', 'maxCatchUp', 'workspaceId', 'environmentProfile', 'missedFirePolicy'];
    for (const name of editableNames) {
      const el = form.elements.namedItem(name) as HTMLInputElement | HTMLSelectElement | null;
      if (el && 'disabled' in el) el.disabled = locked;
    }
    // Archived schedules submit as Close, so the managed override only
    // gates the button for live managed schedules.
    if (submitBtn) submitBtn.disabled = Boolean(currentSchedule.managedBy && !currentSchedule.archived && !form.elements.overrideManaged?.checked);
    if (!locked) bindScheduleModeFields(form);
  };
  if (form.elements.overrideManaged) {
    form.elements.overrideManaged.onchange = syncEditLock;
  }
  syncEditLock();

  const previewBtn = form.querySelector<HTMLButtonElement>('[data-schedule-preview-btn]');
  const previewHost = form.querySelector<HTMLElement>('[data-schedule-preview]');
  if (previewBtn && previewHost) {
    previewBtn.onclick = async () => {
      previewBtn.disabled = true;
      previewHost.innerHTML = renderPlaceholder('Computing upcoming occurrences…', 'subtle');
      try {
        const rawBody = buildScheduleRawPayload(form, defaultStart, {
          count: 5,
          environmentProfile: form.elements.environmentProfile?.value?.trim() || '',
        });
        const res = await hubPostJSON('/v1/schedules/preview', rawBody);
        previewHost.innerHTML = renderSchedulePreviewOccurrences(res);
      } catch (err: any) {
        previewHost.innerHTML = renderNotice(err?.message || 'Preview failed.', { error: true });
      } finally {
        previewBtn.disabled = false;
      }
    };
  }

  const reloadBtn = form.querySelector<HTMLButtonElement>('[data-schedule-reload-btn]');
  if (reloadBtn) {
    reloadBtn.onclick = async () => {
      reloadBtn.disabled = true;
      try {
        const latest = await fetchExactSchedule(id);
        currentSchedule = latest.schedule;
        const summaryEl = form.querySelector<HTMLElement>('details.execution-contract');
        if (summaryEl) {
          summaryEl.outerHTML = renderScheduleInspectionSummary(currentSchedule);
        }
        // Ownership/archived transitions must be reflected immediately:
        // retitle the dialog, relabel submit (Close when archived), and
        // inject the managed-override control if the schedule became
        // deployment-managed after this dialog opened.
        const dialogEl = form.closest('dialog');
        const titleText = `${currentSchedule.archived ? 'Inspect' : 'Edit'} schedule · ${id}`;
        if (dialogEl) dialogEl.setAttribute('aria-label', titleText);
        const headingEl = form.querySelector<HTMLElement>('.ops-dialog-head h2');
        if (headingEl) headingEl.textContent = titleText;
        const submitEl = form.querySelector<HTMLButtonElement>('[type=submit]');
        if (submitEl) submitEl.textContent = currentSchedule.archived ? 'Close' : 'Save';
        // Keep the managed warning in sync with ownership transitions:
        // inject it (after the summary) when the schedule became managed,
        // update its deployment name on rename, and remove it when the
        // schedule is no longer live-managed.
        const managedCheckbox = form.elements.overrideManaged as HTMLInputElement | null;
        const managedLabel = managedCheckbox?.closest('label') as HTMLElement | null;
        const managedNotice = managedLabel?.previousElementSibling as HTMLElement | null;
        if (currentSchedule.managedBy && !currentSchedule.archived) {
          const warningText = `Managed by deployment "${currentSchedule.managedBy}". Manage definition changes via the deployment to avoid drift.`;
          if (managedCheckbox && managedLabel) {
            if (managedNotice?.classList.contains('notice')) managedNotice.textContent = warningText;
          } else {
            const warningMarkup = renderViewTemplate('operations-hub/schedule-managed-warning', [viewValue(esc(warningText))]);
            const summary = form.querySelector<HTMLElement>('details.execution-contract');
            if (summary) summary.insertAdjacentHTML('afterend', warningMarkup);
            else form.insertAdjacentHTML('afterbegin', warningMarkup);
            if (form.elements.overrideManaged) form.elements.overrideManaged.onchange = syncEditLock;
          }
        } else if (managedLabel) {
          if (managedNotice?.classList.contains('notice')) managedNotice.remove();
          managedLabel.remove();
        }
        // Refresh the revision baseline only: unsaved edits stay in the
        // form (the conflict notice promised they are preserved), and the
        // next save applies them against the latest revision.
        syncEditLock();
        reloadBtn.hidden = true;
        const statusEl = form.querySelector<HTMLElement>('[data-form-status]');
        if (statusEl) {
          statusEl.textContent = `Reloaded revision r${currentSchedule.revision || 1}. Your unsaved edits remain in the form.`;
        }
      } catch (err: any) {
        const statusEl = form.querySelector<HTMLElement>('[data-form-status]');
        if (statusEl) statusEl.textContent = err?.message || 'Failed to reload schedule.';
      } finally {
        reloadBtn.disabled = false;
      }
    };
  }
}

async function previewPersistedSchedule(id: string) {
  const result = await hubPost(`/v1/schedules/${hubID(id)}/test`, { count: 5 });
  const stateNote = result.archived
    ? 'Archived — this schedule will not fire.'
    : result.paused
      ? 'Paused — this schedule will not fire until resumed.'
      : '';
  const content = (stateNote ? renderNotice(stateNote, { error: Boolean(result.archived) }) : '') + renderSchedulePreviewOccurrences(result);
  hubDialog(`Schedule preview · ${id}`, content, async () => {}, 'Close');
}

async function refreshedScheduleRevision(id: string): Promise<number | null> {
  try {
    const { schedule } = await fetchExactSchedule(id);
    return schedule?.revision ?? null;
  } catch {
    return null;
  }
}

async function pauseOperationalSchedule(id: string, expectedRevision: number) {
  const fields = renderViewTemplate('operations-hub/schedule-pause-confirm', [
    viewValue(esc(id)),
    viewValue(esc(`r${expectedRevision}`)),
  ]);
  let rev = expectedRevision;
  hubDialog(`Pause schedule · ${id}`, fields, async f => {
    try {
      await hubPost(`/v1/schedules/${hubID(id)}/pause`, { expectedRevision: rev });
    } catch (err: any) {
      await loadAutomation();
      if (err?.code === 'MUXLIO_AUTOMATION_ARCHIVED') throw Error('This schedule is archived and cannot be paused. The list has been refreshed.');
      if (err?.status === 409) {
        const latestRev = await refreshedScheduleRevision(id);
        if (latestRev != null && latestRev !== rev) {
          rev = latestRev;
          const revEl = f.querySelector('[data-schedule-revision]');
          if (revEl) revEl.textContent = `r${rev}`;
          throw Error(`Schedule changed elsewhere; refreshed to r${rev}. Click "Pause schedule" again to retry with the current revision.`);
        }
        throw Error('Schedule changed elsewhere (revision conflict). The list has been refreshed — reopen to retry.');
      }
      throw err;
    }
    await loadAutomation();
  }, 'Pause schedule');
}

async function resumeOperationalSchedule(id: string, expectedRevision: number) {
  const fields = renderViewTemplate('operations-hub/schedule-resume-confirm', [
    viewValue(esc(id)),
    viewValue(esc(`r${expectedRevision}`)),
  ]);
  let rev = expectedRevision;
  hubDialog(`Resume schedule · ${id}`, fields, async f => {
    const missedFirePolicy = f.elements.missedFirePolicy?.value || '';
    const body: Record<string, any> = { expectedRevision: rev };
    if (missedFirePolicy) body.missedFirePolicy = missedFirePolicy;
    try {
      await hubPost(`/v1/schedules/${hubID(id)}/resume`, body);
    } catch (err: any) {
      await loadAutomation();
      if (err?.code === 'MUXLIO_AUTOMATION_ARCHIVED') throw Error('This schedule is archived and cannot be resumed. The list has been refreshed.');
      if (err?.status === 409) {
        const latestRev = await refreshedScheduleRevision(id);
        if (latestRev != null && latestRev !== rev) {
          rev = latestRev;
          const revEl = f.querySelector('[data-schedule-revision]');
          if (revEl) revEl.textContent = `r${rev}`;
          throw Error(`Schedule changed elsewhere; refreshed to r${rev}. Click "Resume schedule" again to retry with the current revision.`);
        }
        throw Error('Schedule changed elsewhere (revision conflict). The list has been refreshed — reopen to retry.');
      }
      throw err;
    }
    await loadAutomation();
  }, 'Resume schedule');
}

async function archiveOperationalSchedule(id: string, expectedRevision: number) {
  const fields = renderViewTemplate('operations-hub/schedule-archive-confirm', [
    viewValue(esc(id)),
    viewValue(esc(`r${expectedRevision}`)),
  ]);
  let rev = expectedRevision;
  hubDialog(`Archive schedule · ${id}`, fields, async f => {
    try {
      await hubPost(`/v1/schedules/${hubID(id)}/archive`, { expectedRevision: rev });
    } catch (err: any) {
      await loadAutomation();
      if (err?.code === 'MUXLIO_AUTOMATION_ARCHIVED') throw Error('This schedule is already archived. The list has been refreshed.');
      if (err?.status === 409) {
        const latestRev = await refreshedScheduleRevision(id);
        if (latestRev != null && latestRev !== rev) {
          rev = latestRev;
          const revEl = f.querySelector('[data-schedule-revision]');
          if (revEl) revEl.textContent = `r${rev}`;
          throw Error(`Schedule changed elsewhere; refreshed to r${rev}. Click "Archive schedule" again to retry with the current revision.`);
        }
        throw Error('Schedule changed elsewhere (revision conflict). The list has been refreshed — reopen to retry.');
      }
      throw err;
    }
    await loadAutomation();
  }, 'Archive schedule');
}

async function runOperationalScheduleNow(id: string, expectedRevision: number) {
  const { inputText, schedule } = await fetchExactSchedule(id);
  const liveRevision = schedule.revision || expectedRevision;
  const fields = renderViewTemplate('operations-hub/schedule-run-now-form', [
    viewValue(esc(id)),
    viewValue(esc(`r${liveRevision}`)),
    viewValue(hubText('Run input JSON (optional override)', 'input', inputText, 'required')),
  ]);
  hubDialog(`Run schedule now · ${id}`, fields, async f => {
    const rawInput = f.elements.input.value.trim();
    hubJSON(rawInput, 'Run input');
    const bypassOverlap = Boolean(f.elements.bypassOverlap?.checked);
    // Splice the raw input text verbatim: parse/stringify would rewrite
    // numeric literals (e.g. big integers lose precision through Number).
    const parts = [`"input":${rawInput}`];
    if (bypassOverlap) parts.push('"bypassOverlap":true');
    parts.push(`"expectedRevision":${liveRevision}`);
    const body = `{${parts.join(',')}}`;
    let fire: any;
    try {
      fire = await hubPostJSON(`/v1/schedules/${hubID(id)}/run-now`, body);
    } catch (err: any) {
      if (err?.status === 409) {
        const conflictEl = document.getElementById('message');
        if (conflictEl) conflictEl.innerHTML = renderNotice(`Run skipped: ${err?.message || 'the schedule changed or a run overlaps'}. Reload and retry.`, { error: true });
        return;
      }
      throw err;
    }
    await loadAutomation();
    const stateLabel = fire?.state || 'submitted';
    const reasonText = fire?.reason ? ` — ${fire.reason}` : '';
    const runLink = fire?.runId ? ` · ${hubRun(fire.runId)}` : '';
    const noticeHtml = renderViewTemplate('operations-hub/schedule-run-now-outcome', [
      viewValue(esc(stateLabel)),
      viewValue(esc(reasonText)),
      viewValue(runLink),
    ]);
    const msgEl = document.getElementById('message');
    if (msgEl) msgEl.innerHTML = renderNotice('', { error: stateLabel === 'skipped' });
    const statusTarget = msgEl?.querySelector('[role="status"],[role="alert"]');
    if (statusTarget) statusTarget.innerHTML = noticeHtml;
  }, 'Run now');
}

async function createOperationalAutomation(){
 const kind=hubState.automation;if(kind==='deadletters')return;
 const workflow=kind==='subscriptions'?'':renderWorkflowVersionPicker((await api('/v1/workflow-versions')).workflowVersions||[]);
 if(kind!=='subscriptions'&&!workflow)throw Error('Register a workflow version before creating automation.');
 // Fetch workspace catalog for schedule and webhook forms (best-effort).
 const [catalogResult, envProfiles] = await Promise.all([
   (kind === 'schedules' || kind === 'triggers')
     ? fetchWorkspaceCatalog(AbortSignal.timeout(5000)).catch((): WorkspaceCatalogResult => ({ kind: 'unavailable', message: '' }))
     : Promise.resolve(null),
   (kind === 'schedules' || kind === 'triggers')
     ? fetchEnvironmentProfiles()
     : Promise.resolve(null),
 ]);
 const workspaceField = catalogResult ? renderWorkspacePickerField(catalogResult, { preferred: preferredWorkspaceId(catalogResult.kind === 'ok' ? catalogResult.workspaces : []) }) : '';
 const envProfileField = (kind === 'schedules' || kind === 'triggers') ? renderEnvironmentProfileField(envProfiles, '') : '';
 const previewMarkup = kind === 'schedules' ? renderViewTemplate('operations-hub/schedule-preview-section') : '';
 let fields=hubField('Name','id','text','',renderViewTemplate("operations-hub/fields-fragment"));
 if(kind==='schedules')fields+=workflow+renderScheduleFields()+workspaceField+envProfileField+previewMarkup;
 if(kind==='triggers')fields+=workflow+hubField('Signing secret','secret','password','',renderViewTemplate("operations-hub/create-operational-automation-fragment-3"))+hubText('Input mapping JSON (optional; empty uses the event payload)','mapping')+hubField('Deduplication window, seconds','dedup','number','86400',renderViewTemplate("operations-hub/create-operational-automation-fragment-4"))+workspaceField+envProfileField+renderPlaceholder("Incoming payloads must use the configured HMAC signature. Secrets are write-only.", "subtle");
 if(kind==='subscriptions')fields+=hubField('Destination URL','target','url','',renderViewTemplate("operations-hub/create-operational-automation-fragment-5"))+hubField('Signing secret','secret','password','',renderViewTemplate("operations-hub/create-operational-automation-fragment-3"))+hubField('Event types, comma separated','events','text','run.succeeded,run.failed','required')+hubField('Maximum retries','retries','number','5',renderViewTemplate("operations-hub/create-operational-automation-fragment-6"))+hubField('Payload fields to redact, comma separated','redact')+renderPlaceholder("Creating a subscription enables signed deliveries to this destination.", "subtle");
 const defaultStart = new Date(Date.now() + 60_000);
 defaultStart.setUTCSeconds(0, 0);
 const form=hubDialog(`Create ${kind==='schedules'?'schedule':kind==='triggers'?'webhook':'subscription'}`,fields,async f=>{
  const v=f.elements,body: Record<string, any>={id:v.id.value};
  if (kind === 'schedules') {
    const input = v.input.value.trim();
    hubJSON(input, "Run input");
    const workspaceId = getFormWorkspaceId(f);
    const environmentProfile = v.environmentProfile?.value?.trim() || '';
    const definition = JSON.stringify({...body, ...scheduleRequest(f, defaultStart), workspaceId, ...(environmentProfile ? {environmentProfile} : {})});
    // Send the original JSON so numeric literals reach the coordinator intact.
    await hubPostJSON("/v1/schedules", `{"input":${input},${definition.slice(1)}`);
  } else {
    if(kind==='triggers'){Object.assign(body,{workflowDigest:v.workflowDigest.value,secret:v.secret.value,deduplicationSeconds:Number(v.dedup.value),enabled:true});if(v.mapping.value.trim())body.inputMapping=hubJSON(v.mapping.value,'Input mapping');const wsId=getFormWorkspaceId(f);body.workspaceId=wsId;const envProfile=v.environmentProfile?.value?.trim()||'';if(envProfile)body.environmentProfile=envProfile;}
    if(kind==='subscriptions')Object.assign(body,{target:v.target.value,secret:v.secret.value,eventTypes:v.events.value.split(',').map(s=>s.trim()).filter(Boolean),redactFields:v.redact.value.split(',').map(s=>s.trim()).filter(Boolean),maxRetries:Number(v.retries.value),enabled:true});
    await hubPost(`/v1/${kind}`,body);
    if(v.secret)v.secret.value='';
  }
  await loadAutomation();
 },'Create');
 if(catalogResult)initWorkspacePicker(form, 'workspaceId');
 if(kind==='schedules'){
  form.elements.startAt.value = scheduleLocalMinute(defaultStart);
  bindScheduleModeFields(form);
  const previewBtn = form.querySelector<HTMLButtonElement>('[data-schedule-preview-btn]');
  const previewHost = form.querySelector<HTMLElement>('[data-schedule-preview]');
  if (previewBtn && previewHost) {
    previewBtn.onclick = async () => {
      previewBtn.disabled = true;
      previewHost.innerHTML = renderPlaceholder('Computing upcoming occurrences…', 'subtle');
      try {
        const rawBody = buildScheduleRawPayload(form, defaultStart, {
          id: form.elements.id.value.trim() || 'preview',
          count: 5,
        });
        const res = await hubPostJSON('/v1/schedules/preview', rawBody);
        previewHost.innerHTML = renderSchedulePreviewOccurrences(res);
      } catch (err: any) {
        previewHost.innerHTML = renderNotice(err?.message || 'Preview failed.', { error: true });
      } finally {
        previewBtn.disabled = false;
      }
    };
  }
 }
}

async function loadRunComparison(){
 const form=(document.getElementById('compareRunsForm') as UIElement);if(!form)return;
 const params=new URLSearchParams(currentRoute().split('?')[1]||'');
 if(params.has('before'))form.elements.before.value=params.get('before');if(params.has('after'))form.elements.after.value=params.get('after');
 const recent=await api('/v1/runs?limit=200');hubSet('comparisonRunChoices',(recent.runs||[]).map(r=>renderViewTemplate("shared/select-option", [viewValue(esc(r.id)), viewValue(esc(`${r.workflowName||'Workflow'} · ${r.state}`))])).join(''));
 if(params.get('before')&&params.get('after'))await compareOperationalRuns(params.get('before'),params.get('after'));
}
async function compareOperationalRuns(before,after){
 hubSet('comparisonResult',renderPlaceholder("Comparing recorded histories…", "subtle"));
 return hubRead('comparisonResult',async isCurrent=>{
  const data=await api(`/v1/runs/${hubID(before)}/compare?other=${hubID(after)}`);if(!isCurrent())return '';hubState.comparison=data;hubState.comparisonOffset=0;return comparisonMarkup(data);
 });
}
function comparisonMarkup(data){
 const rows=(data.activations||[]).filter(a=>!(document.getElementById('compareChangedOnly') as UIElement)?.checked||a.changed),offset=hubState.comparisonOffset;
 return renderViewTemplate("operations-hub/comparison-markup-ops-comparison-summary", [viewValue(hubMetric('Pinned plan',data.planChanged?'Changed':'Same')), viewValue(hubMetric('Inputs',data.inputsChanged?'Changed':'Same')), viewValue(hubMetric('Results',data.resultsChanged?'Changed':'Same')), viewValue(hubMetric('Reused outputs',data.reusedOutputs?.length??0)), viewValue(hubButton('compare-inputs','Inspect inputs and plans')), viewValue(hubButton('fork-source','Fork baseline',renderViewTemplate("operations-hub/load-ops-dashboard-fragment-2", [viewValue(esc(data.before.id))]))), viewValue((document.getElementById('compareChangedOnly') as UIElement)?.checked?' checked':''), viewValue([data.before,data.after].map((run,i)=>renderViewTemplate("operations-hub/comparison-markup-ops-comparison-side", [viewValue(i?'Comparison':'Baseline'), viewValue(hubRun(run.id)), viewValue(hubStatus(run.state)), viewValue(esc(MuxlioFormat.elapsed(run.createdAt,run.updatedAt))), viewValue(buildUsageGridMarkup(i?data.afterAccounting:data.beforeAccounting))])).join('')), viewValue(rows.length)])+hubTable(['Node / scope','Baseline','Comparison','Change',''],rows.slice(offset,offset+50).map(a=>renderViewTemplate("operations-hub/comparison-markup-tr", [viewValue(esc(a.nodeId)), viewValue(esc(a.scopePath?.join(' / ')||'root')), viewValue(hubStatus(a.before?.state)), viewValue(hubStatus(a.after?.state)), viewValue(a.changed?'Changed':'Same'), viewValue(hubButton('compare-node','Inspect outputs',renderViewTemplate("operations-hub/comparison-markup-fragment", [viewValue(data.activations.indexOf(a))])))])),'No matching node outcomes')+hubPager('comparison',offset,offset+50<rows.length);
}
async function forkOperationalRun(id){
 const [run,graph,registry]=await Promise.all([api(`/v1/runs/${hubID(id)}`),api(`/v1/runs/${hubID(id)}/graph`),api('/v1/workflow-versions')]);
 const versions=registry.workflowVersions||[],candidates=(graph.activations||[]).filter(a=>a.state==='succeeded');
 const workflow=renderWorkflowVersionPicker(versions, {label:'Pinned workflow', name:'planDigest', fallbackLabel:'Original pinned plan'});
 const fields=renderViewTemplate("operations-hub/fields-subtle", [viewValue(hubRun(id)), viewValue(workflow), viewValue(hubText('Fork input JSON','input',JSON.stringify(run.input??null,null,2),'required')), viewValue(candidates.map(a=>renderViewTemplate("operations-hub/fields-ops-check", [viewValue(esc(a.id)), viewValue(esc(a.nodeId)), viewValue(esc(a.scopePath?.join(' / ')||'root'))])).join('')||renderViewTemplate("operations-hub/fields-p"))]);
 hubDialog('Fork run',fields,async f=>{
  const body: Record<string, any>={input:hubJSON(f.elements.input.value,'Fork input'),reuseActivations:[...f.querySelectorAll('[name="reuse"]:checked')].map(x=>x.value),start:f.elements.start.checked};
  if(f.elements.planDigest.value)body.planDigest=f.elements.planDigest.value;
  const result=await hubPost(`/v1/runs/${hubID(id)}/fork`,body);navigateTo(`/runs/${hubID(result.runId)}`);
 },'Create fork');
}

async function loadRetention(){
 const offset=hubState.retentionOffset;
 return hubRead('retentionPins',async()=>{
  const page=await api(`/v1/retention?offset=${offset}&limit=50`),policy=page.policy||{};
  hubSet('retentionPolicy',[['Events',policy.eventHistory],['Worker output',policy.stdoutStderr],['Artifacts',policy.artifacts],['Plan cache',policy.caches],['Run workspaces',policy.workspaces]].map(([label,n])=>hubMetric(label,n===0?'No automatic expiry':n==null?'Unavailable':fmtDuration(n/1e6),'Default retention after run completion')).join(''));
  return renderPlaceholder(`${page.total??0} explicit pins. Automatic cleanup checks every 15 minutes when the runtime is idle. Active, pinned, and uncertain work stays protected.`, "subtle retention-pins-summary")+hubTable(['Kind','Pinned identity',''],(page.pins||[]).map(p=>renderViewTemplate("operations-hub/load-retention-ops-id", [viewValue(esc(p.kind)), viewValue(p.kind==='run'?hubRun(p.id):esc(p.id)), viewValue(hubButton('unpin','Review unpin',renderViewTemplate("operations-hub/render-fragment-2", [viewValue(esc(p.kind)), viewValue(esc(p.id))])))])),'No explicit pins')+hubPager('retention',offset,page.hasMore);
 });
}
function addRetentionPin(kind='run',id=''){
 hubDialog('Pin data',renderViewTemplate("operations-hub/add-retention-pin-subtle", [viewValue(['run','plan','artifact'].map(k=>renderViewTemplate("operations-hub/add-retention-pin-option", [viewValue(k===kind?' selected':''), viewValue(k)])).join('')), viewValue(hubField('Target ID','id','text',id,'required'))]),async f=>{await hubPost('/v1/retention',{kind:f.elements.kind.value,id:f.elements.id.value.trim(),pinned:true});await refreshRetentionContext()},'Pin');
}
function setRetentionDeadline(id=''){
 const form=hubDialog('Set run retention deadline',renderViewTemplate("operations-hub/form-subtle", [viewValue(hubField('Run ID','id','text',id,'required')), viewValue(hubField('Retain until','until','datetime-local'))]),async f=>{await hubPost('/v1/retention',{kind:'run',id:f.elements.id.value.trim(),retainedUntil:f.elements.until.value?new Date(f.elements.until.value).toISOString():null});await refreshRetentionContext()},'Set deadline');
 const preview=async()=>{const key=form.elements.id.value.trim();if(!key)return;try{const run=await api(`/v1/runs/${hubID(key)}?summary=true`);if(form.elements.id.value.trim()!==key)return;form.querySelector<UIElement>('[data-retention-current]').textContent=`Current state: ${run.state}. ${run.pinned?'Pinned. ':''}${run.retainedUntil?'Current deadline: '+date(run.retainedUntil):'Default retention policy.'}`;if(run.retainedUntil){const d=new Date(run.retainedUntil);d.setMinutes(d.getMinutes()-d.getTimezoneOffset());form.elements.until.value=d.toISOString().slice(0,16)}}catch(err){form.querySelector<UIElement>('[data-retention-current]').textContent=err.message}};
 form.elements.id.onchange=preview;if(id)preview();
}
async function refreshRetentionContext(){if(currentRoute().split('?')[0]==='/retention')await loadRetention();else if(current)await openRun(current)}

function evidenceDocument(documents){
 if(documents.length===1){const doc=documents[0];if(doc?.manifest?.datasetId&&Array.isArray(doc.results))return {kind:'evaluation',document:doc};if(Array.isArray(doc?.configurations)||doc?.manifest?.suite&&Array.isArray(doc.observations))return {kind:'benchmark',document:doc};}
 const manifest=documents.find(doc=>doc?.suite==='muxlio-reference/v1'),observations=documents.filter(doc=>doc?.schemaVersion===1&&typeof doc.case==='string'&&typeof doc.correct==='boolean');
 if(manifest&&observations.length)return {kind:'benchmark',document:{manifest,observations}};
 throw Error('Choose evaluation results, a benchmark comparison, or a benchmark manifest with observation files.');
}
async function loadEvidence(){
 const offset=hubState.reportOffset;
 return hubRead('evidenceList',async()=>{
  const page=await api(`/v1/reports?offset=${offset}&limit=50`);
  return hubTable(['Report','Type','Imported',''],(page.reports||[]).map(r=>renderViewTemplate("operations-hub/load-evidence-ops-id", [viewValue(esc(r.name)), viewValue(esc(r.id)), viewValue(esc(r.kind)), viewValue(esc(date(r.importedAt))), viewValue(hubButton('view-report','Inspect',renderViewTemplate("operations-hub/load-evidence-fragment", [viewValue(esc(r.id))]))), viewValue(hubButton('compare-report','Compare with open report',renderViewTemplate("operations-hub/load-evidence-fragment", [viewValue(esc(r.id))])))])),'No imported evidence')+hubPager('reports',offset,page.hasMore);
 });
}
function reportRows(report){
 const doc=report.document;
 if(report.kind==='evaluation')return (doc.results||[]).map(row=>({group:row.versionId,case:row.caseId,correct:row.execution?.success===true,expected:1,collected:1,duration:row.durationMs,state:row.execution?.state,runId:row.execution?.runId,scores:row.scores,accounting:row.execution?.accounting,error:row.error||row.outputError||row.execution?.error,output:row.execution?.output}));
 if(Array.isArray(doc.observations))return doc.observations.map(row=>({group:doc.manifest?.revision||'Recorded configuration',case:`${row.case} / repetition ${row.repetition}`,correct:row.correct,expected:1,collected:1,duration:row.wallTimeMs,state:row.correct?'correct':'failed',runId:row.run?.id,accounting:row.accounting,error:row.error,queue:row.queue,raw:row}));
 return (doc.configurations||[]).flatMap((config,i)=>(config.cases||[]).map(row=>({group:`Configuration ${i+1}`,case:row.case,correct:row.correct,expected:row.planned,collected:row.collected,duration:row.correctWallMedianMs,state:`${row.correct} correct / ${row.collected} collected`,accounting:row.accounting,raw:row,manifest:config.manifest})));
}
function benchmarkFacts(row){
 const sample=row.raw;if(!sample)return '';
 const verdict=value=>value===true?'Passed':value===false?'Failed':'Unavailable';
 const outcomes=value=>Array.isArray(value)?`${value.filter(v=>v===true).length} passed · ${value.filter(v=>v===false).length} failed · ${value.filter(v=>v==null).length} unavailable`:verdict(value);
 const facts=[];
 if('correctWallP95Ms'in sample)facts.push(['P95 correct duration',fmtDuration(sample.correctWallP95Ms)]);
 if('queueMedianMs'in sample)facts.push(['Queue median',fmtDuration(sample.queueMedianMs)],['Queue P95',fmtDuration(sample.queueP95Ms)]);
 if('recoveryCorrect'in sample||'recovery'in sample)facts.push(['Recovery verification',outcomes(sample.recovery??sample.recoveryCorrect)]);
 if('cancellationCorrect'in sample||'cancellation'in sample)facts.push(['Cancellation verification',outcomes(sample.cancellation??sample.cancellationCorrect)]);
 if('manualInterventions'in sample)facts.push(['Manual interventions',sample.manualInterventions]);
 if(sample.run?.state)facts.push(['Execution state',sample.run.state]);
 return facts.length?renderViewTemplate("operations-hub/benchmark-facts-contract-fields", [viewValue(facts.map(([label,value])=>renderDefinitionRow(label, value)).join(''))]):'';
}
function reportProvenance(report){
 const doc=report.document,manifests=doc.manifest?[doc.manifest]:(doc.configurations||[]).map(c=>c.manifest);
 return manifests.map((m,i)=>renderViewTemplate("operations-hub/report-provenance-execution-contract", [viewValue(manifests.length>1?`Configuration ${i+1} · `:''), viewValue([['Dataset',m.datasetId],['Dataset digest',m.datasetDigest],['Suite',m.suite],['Source revision',m.revision||m.gitRevision||m.git?.revision],['Concurrency',m.concurrency],['Worker capacity',m.capacity],['Runner',m.runnerId],['Scorers',m.scorerIds?.join(', ')],['Pricing basis',m.costBasis],['Configuration digest',m.configurationDigest],['Map concurrency',m.mapConcurrency],['Platform',[m.os,m.arch].filter(Boolean).join(' / ')||null],['Models',m.metadata?.models],['Versions',m.metadata?.versions],['Machine',m.metadata?.machine],['Pricing basis',m.metadata?.pricingBasis],['Source hashes',m.sourceHashes]].filter(([,v])=>v!=null).filter(([k])=>!/digest|hashes/i.test(String(k))).map(([k,v])=>renderDefinitionRow(k, typeof v==='object'?JSON.stringify(v):v)).join('')), viewValue(m.versions?renderViewTemplate("operations-hub/report-provenance-ul", [viewValue(m.versions.map(v=>renderViewTemplate("markdown/blocks-li", [viewValue(esc(v.id||'Version'))])).join(''))]):'')])).join('');
}
function evidenceMarkup(report){
 const rows=reportRows(report),groups=new Map();
 if(report.kind==='evaluation')for(const version of report.document.manifest.versions||[])groups.set(version.id,{collected:0,correct:0,expected:0,durations:[]});
 for(const row of rows){if(!groups.has(row.group))groups.set(row.group,{collected:0,correct:0,expected:0,durations:[]});const g=groups.get(row.group);g.collected+=row.collected??0;if(row.expected==null)g.expectedKnown=false;g.expected+=row.expected??0;g.correct+=typeof row.correct==='boolean'?Number(row.correct):row.correct??0;if(typeof row.duration==='number'&&Number.isFinite(row.duration)&&row.duration>=0)g.durations.push(row.duration);}
 if(report.document.observations){const m=report.document.manifest,group=m.revision||'Recorded configuration';if(!groups.has(group))groups.set(group,{collected:0,correct:0,expected:0,durations:[]});groups.get(group).expected=Array.isArray(m.cases)&&Number.isInteger(m.repetitions)?m.cases.length*m.repetitions:null;}
 const summary=[...groups].map(([name,g])=>renderViewTemplate("operations-hub/summary-ops-evidence-group", [viewValue(esc(name)), viewValue(hubMetric('Correct / collected',`${g.correct} / ${g.collected}`)), viewValue(hubMetric('Missing cases',report.kind==='evaluation'||g.expectedKnown===false||g.expected==null?'Unavailable':Math.max(0,g.expected-g.collected),report.kind==='evaluation'?'Expected case identities are not included in this manifest':'')), viewValue(hubMetric(report.kind==='evaluation'?'Mean duration (all outcomes)':report.document.configurations?'Mean of case medians':'Mean duration (all outcomes)',g.durations.length?fmtDuration(g.durations.reduce((a,b)=>Number(a)+Number(b),0)/g.durations.length):'Unavailable',`${g.durations.length} duration measurements`))])).join('');
 const render=items=>hubTable(['Version / configuration','Case','Outcome','Duration','Scores / usage',''],items.map(row=>{
  const scores=Object.entries(row.scores||{}).map(([id,s])=>`${id}: ${typeof (s as any)?.value!=='number'||!Number.isFinite((s as any).value)?'Unavailable':(s as any).value}${(s as any)?.error?' (scorer failed)':''}`).join(' · ');
  return renderViewTemplate("operations-hub/render-tr-3", [viewValue(esc(row.group)), viewValue(esc(row.case)), viewValue(hubStatus(row.state)), viewValue(row.error?renderSmallContent(row.error):''), viewValue(row.runId?renderSmallContent(componentBody(hubRun(row.runId))):''), viewValue(esc(fmtDuration(row.duration))), viewValue(benchmarkFacts(row)), viewValue(esc(scores||'No scores reported')), viewValue(hubAccounting(row.accounting)), viewValue(hubButton('inspect-evidence-row','Inspect',renderViewTemplate("operations-hub/render-fragment-4", [viewValue(rows.indexOf(row))])))]);
 }), 'No result rows');
 return renderViewTemplate("operations-hub/evidence-markup-section-head", [viewValue(esc(report.name)), viewValue(hubButton('export-report','Download original result JSON')), viewValue(reportProvenance(report)), viewValue(summary), viewValue(hubClientPage('evidence-rows',rows,render))]);
}
function hubAccounting(summary){if(!summary)return '';return accountingMeasures(summary).filter(x=>x.key!=='reference-value'||(x.row.effectiveTotal??x.row.knownSubtotal)!=null).map(({label,row})=>{const value=row?.effectiveTotal??row?.knownSubtotal,status=accountingStatus(row);return renderViewTemplate("operations-hub/hub-accounting-small", [viewValue(esc(label)), viewValue(esc(value??(status==='inapplicable'?'Not applicable':'Unavailable'))), viewValue(esc(row?.estimatedFallbackSubtotal!=null?`${status} · includes estimates`:status))])}).join('')}

async function openEvidence(id){
 return hubRead('evidenceDetail',async isCurrent=>{const report=await api(`/v1/reports/${hubID(id)}`);if(!isCurrent())return '';hubState.report=report;return evidenceMarkup(report)});
}
async function compareEvidence(id){
 if(!hubState.report)throw Error('Open a baseline report first.');
 const baseline=hubState.report,other=await api(`/v1/reports/${hubID(id)}`);if(baseline.kind!==other.kind)throw Error('Compare reports of the same type.');
 if(Boolean(baseline.document.configurations)!==Boolean(other.document.configurations))throw Error('Compare reports at the same aggregation level.');
 const left=reportRows(baseline),right=reportRows(other),leftGroups=[...new Set(left.map(r=>r.group))],rightGroups=[...new Set(right.map(r=>r.group))];
 const form=hubDialog('Compare recorded evidence',renderViewTemplate("operations-hub/form-subtle-2", [viewValue(esc(baseline.name)), viewValue(esc(other.name)), viewValue(leftGroups.map(g=>renderViewTemplate("operations-hub/form-option", [viewValue(esc(g))])).join('')), viewValue(rightGroups.map(g=>renderViewTemplate("operations-hub/form-option", [viewValue(esc(g))])).join('')), viewValue(reportProvenance(baseline)), viewValue(reportProvenance(other))]),async()=>{},'Done');
 const render=()=>{
  const leftMap=new Map(left.filter(r=>r.group===form.elements.baseline.value).map(r=>[r.case,r])),rightMap=new Map(right.filter(r=>r.group===form.elements.candidate.value).map(r=>[r.case,r]));
  const keys=[...new Set([...leftMap.keys(),...rightMap.keys()])],aligned=keys.map(k=>({left:leftMap.get(k),right:rightMap.get(k)}));
  form.querySelector<UIElement>('[data-evidence-comparison]').innerHTML=hubClientPage('evidence-comparison',aligned,items=>hubTable(['Case','Baseline outcome','Comparison outcome','Baseline duration','Comparison duration'],items.map(({left:a,right:b})=>renderViewTemplate("shared/table-row-five", [viewValue(esc((a||b).case)), viewValue(esc(a?.state??'Unavailable')), viewValue(esc(b?.state??'Unavailable')), viewValue(esc(fmtDuration(a?.duration))), viewValue(esc(fmtDuration(b?.duration)))]))));
 };form.elements.baseline.onchange=render;form.elements.candidate.onchange=render;render();
}

const baseOperationalRun=renderRunOperations;
// @ts-expect-error TS2630: classic scripts intentionally replace this shared view hook.
renderRunOperations=function(run){
 baseOperationalRun(run);
 const fork=(document.getElementById('forkRunBtn') as UIElement);if(fork)fork.hidden=false;
 const deadline=run.deadlineSeconds?Date.parse(run.createdAt)+run.deadlineSeconds*1000:null,remaining=deadline==null?'No deadline':fmtDuration(Math.max(0,deadline-Date.now()));
 const host=(document.getElementById('runOperationalControls') as UIElement);
 if(host)host.innerHTML=renderViewTemplate("operations-hub/host-inner-html-ops-metrics", [viewValue(hubMetric('Deadline remaining',stateIsTerminal(run.state)?'Run finished':remaining,deadline?date(deadline):'')), viewValue(hubMetric('Attempts / limit',`${run.overview?.attempts??0} / ${run.limits?.maxAttempts??'Unlimited'}`)), viewValue(hubMetric('Activations / limit',`${run.overview?.activations??0} / ${run.limits?.maxActivations??'Unlimited'}`)), viewValue(hubMetric('Retention',run.pinned?'Pinned':run.retainedUntil?date(run.retainedUntil):'Default policy')), viewValue(hubButton('pin-run',run.pinned?'Review unpin':'Pin run',renderViewTemplate("operations-hub/host-inner-html-fragment", [viewValue(esc(run.id)), viewValue(run.pinned?'true':'false')]))), viewValue(hubButton('run-deadline','Retention deadline',renderViewTemplate("operations-hub/load-ops-dashboard-fragment-2", [viewValue(esc(run.id))])))]);
};
function stateIsTerminal(state){return ['succeeded','failed','cancelled'].includes(state)}

async function loadArtifactRevisions(run,target='runRevisionsPanel',pageIndex=null){
 let view=revisionViews.get(target);if(!view||view.run!==run){view={run,page:0,cursors:[0],items:[]};revisionViews.set(target,view)}if(pageIndex!=null)view.page=pageIndex;
 return hubRead(target,async()=>{
  const data=await api(`/v1/revisions?runId=${hubID(run)}&before=${view.cursors[view.page]||0}&limit=50`);view.items=data.revisions||[];view.cursors[view.page+1]=data.nextBefore;
  return renderPlaceholder("Intermediate observations are immutable evidence, separate from committed final outputs.", "subtle")+hubTable(['Revision','Node / attempt','Recorded at','Availability',''],view.items.map(event=>{
   const ref=event.payload?.snapshot||{};
   return renderViewTemplate("operations-hub/load-artifact-revisions-ops-id", [viewValue(esc(ref.name||'Snapshot')), viewValue(esc(ref.path||ref.mime||'')), viewValue(esc(event.payload?.activationId||'Unavailable')), viewValue(esc(event.subjectId)), viewValue(esc(date(event.timestamp))), viewValue(esc(revisionAvailability.get(ref.digest)||'Not checked')), viewValue(hubButton('view-revision','View',renderViewTemplate("operations-hub/load-artifact-revisions-fragment", [viewValue(target), viewValue(event.seq)]))), viewValue(ref.digest?hubButton('pin-revision','Pin',renderViewTemplate("operations-hub/load-artifact-revisions-fragment-2", [viewValue(esc(ref.digest))]))+hubButton('check-artifact','Check availability',renderViewTemplate("operations-hub/load-artifact-revisions-fragment-2", [viewValue(esc(ref.digest))])):'')]);
  }),'No intermediate revisions recorded')+hubPager(`revisions-${target}`,view.page*50,data.hasMore);
 });
}
const baseOperationalTab=showWbTab;
// @ts-expect-error TS2630: classic scripts intentionally replace this shared view hook.
showWbTab=function(tab){baseOperationalTab(tab);if(tab==='artifacts'&&current)loadArtifactRevisions(current)};
const baseAttemptRowMarkup=attemptRowMarkup;
// @ts-expect-error TS2630: classic scripts intentionally replace this shared view hook.
attemptRowMarkup=function(attempt){const markup=baseAttemptRowMarkup(attempt);return attempt.awaitReconciliationReason?markup.replace(renderViewTemplate("operations-hub/attempt-row-markup-article"),renderViewTemplate("operations-hub/attempt-row-markup-attempt-outcome", [viewValue(hubButton('resolve','Resolve uncertain execution',renderViewTemplate("operations-hub/load-ops-dashboard-fragment", [viewValue(esc(attempt.runId||current)), viewValue(esc(attempt.id))])))])):markup};

document.addEventListener('change',event=>{
 if((event.target as UIElement).id==='operationKind'){hubState.operationOffset=0;loadOpsDashboard()}
 if((event.target as UIElement).id==='compareChangedOnly'&&hubState.comparison){hubState.comparisonOffset=0;hubSet('comparisonResult',comparisonMarkup(hubState.comparison))}
});
document.addEventListener('submit',async event=>{
 const form=(event.target as UIElement);
 if(form.id==='artifactRevisionsForm'){event.preventDefault();await loadArtifactRevisions(form.elements.run.value.trim(),'globalRevisions',0);return;}
 if(form.id==='compareRunsForm'){event.preventDefault();const before=form.elements.before.value.trim(),after=form.elements.after.value.trim();if(before&&after){const hash=`/compare?before=${hubID(before)}&after=${hubID(after)}`;if(currentRoute()===hash)await compareOperationalRuns(before,after);else navigateTo(hash);}return;}
 if(form.id!=='importReportForm')return;
 event.preventDefault();const status=form.querySelector<UIElement>('[role="status"]'),button=form.querySelector<UIElement>('[type="submit"]');button.disabled=true;status.textContent='Importing recorded results…';
 try{const files=[...form.elements.files.files];if(files.reduce((n,f)=>n+f.size,0)>7*1024*1024)throw Error('Choose result files totaling at most 7 MiB.');const docs=await Promise.all(files.map(async f=>hubJSON(await f.text(),f.name))),body=evidenceDocument(docs);(body as any).name=form.elements.name.value.trim();const result=await hubPost('/v1/reports',body);status.textContent='Imported immutable result evidence.';form.reset();await loadEvidence();await openEvidence(result.id);}catch(err){status.textContent=err.message}finally{button.disabled=false}
});
document.addEventListener('click',async event=>{
 const worker=(event.target as UIElement).closest<UIElement>('[data-worker-focus]');if(worker){event.preventDefault();(document.getElementById('worker-roster-'+hubID(worker.dataset.workerFocus)) as UIElement)?.scrollIntoView({block:'center'});return;}
 const tab=(event.target as UIElement).closest<UIElement>('[data-automation-tab]');if(tab){hubState.automation=tab.dataset.automationTab;hubState.automationOffset=0;hubSet('automationHistory','');await loadAutomation();return;}
 const pager=(event.target as UIElement).closest<UIElement>('[data-hub-page]');if(pager&&!pager.disabled){
  const key=pager.dataset.hubPage,offset=Number(pager.dataset.offset);
  if(key==='operations'){hubState.operationOffset=offset;await loadOpsDashboard()}
  else if(key==='retention'){hubState.retentionOffset=offset;await loadRetention()}
  else if(key==='reports'){hubState.reportOffset=offset;await loadEvidence()}
  else if(key==='comparison'){hubState.comparisonOffset=offset;hubSet('comparisonResult',comparisonMarkup(hubState.comparison))}
  else if(key==='deadletters'){hubState.automationOffset=offset;await loadAutomation()}
  else if(key==='automation-history'&&hubState.history){await showAutomationHistory(hubState.history.kind,hubState.history.id,offset)}
  else if(key.startsWith('revisions-')){const target=key.slice('revisions-'.length),view=revisionViews.get(target);if(view)await loadArtifactRevisions(view.run,target,offset/50)}
  else{const page=hubPages.get(key),container=pager.closest<UIElement>('[data-hub-container]');if(page&&container){page.offset=offset;container.innerHTML=page.render(page.items.slice(offset,offset+50))+hubPager(key,offset,offset+50<page.items.length);}}
  return;
 }
 const fork=(event.target as UIElement).closest<UIElement>('#forkRunBtn');if(fork){try{await forkOperationalRun(current)}catch(err){message(err.message,true)}return;}
 const button=(event.target as UIElement).closest<UIElement>('[data-ops-action]');if(!button||button.disabled)return;
 const d=button.dataset;button.disabled=true;
 try{
  switch(d.opsAction){
   case 'refresh-operations':await loadOpsDashboard();break;
   case 'refresh-automation':await loadAutomation();break;
   case 'refresh-retention':await loadRetention();break;
   case 'refresh-evidence':await loadEvidence();break;
   case 'view-revision':{const item=revisionViews.get(d.target)?.items.find(e=>String(e.seq)===d.seq);if(item)showArtifactOutput(item.payload.snapshot,item.payload.snapshot.name);break;}
   case 'pin-revision':addRetentionPin('artifact',d.digest);break;
   case 'check-artifact':{const response=await uiFetch(`/v1/artifacts/${hubID(d.digest)}`,{method:'HEAD'}),label=response.status===200?'Available':response.status===410?'Expired by retention':response.status===404?'Unavailable':'Check failed';revisionAvailability.set(d.digest,label);const field=button.closest<UIElement>('tr')?.querySelector<UIElement>('[data-artifact-availability]');if(field)field.textContent=label;break;}
   case 'view-run':navigateTo(`/runs/${hubID(d.run)}`);break;
   case 'resolve':await resolveOperationalAttempt(d.run||current,d.attempt);break;
   case 'create-automation':await createOperationalAutomation();break;
   case 'edit-schedule':await editOperationalSchedule(d.id);break;
   case 'preview-schedule':await previewPersistedSchedule(d.id);break;
   case 'schedule-pause':await pauseOperationalSchedule(d.id, Number(d.revision||1));break;
   case 'schedule-resume':await resumeOperationalSchedule(d.id, Number(d.revision||1));break;
   case 'archive-schedule':await archiveOperationalSchedule(d.id, Number(d.revision||1));break;
   case 'run-schedule-now':await runOperationalScheduleNow(d.id, Number(d.revision||1));break;
   case 'automation-history':await showAutomationHistory(d.kind,d.id);break;
   case 'automation-toggle':await hubPost('/v1/automation',{kind:d.kind,id:d.id,enabled:d.enabled==='true'});await loadAutomation();break;
   case 'requeue':hubDialog('Requeue delivery',renderViewTemplate("operations-hub/operations-hub-ops-check"),async()=>{await hubPost(`/v1/subscriptions/deliveries/${hubID(d.delivery)}/requeue`,{});await loadAutomation()},'Requeue delivery');break;
   case 'add-pin':addRetentionPin();break;
   case 'set-retention':setRetentionDeadline();break;
   case 'run-deadline':setRetentionDeadline(d.run);break;
   case 'pin-run':if(d.pinned!=='true'){await hubPost('/v1/retention',{kind:'run',id:d.run,pinned:true});await refreshRetentionContext();break;}d.kind='run';d.id=d.run;
   case 'unpin':hubDialog('Remove retention pin',renderViewTemplate("operations-hub/operations-hub-p", [viewValue(esc(d.id))]),async()=>{await hubPost('/v1/retention',{kind:d.kind,id:d.id,pinned:false});await refreshRetentionContext()},'Remove pin');break;
   case 'fork-source':await forkOperationalRun(d.run);break;
   case 'compare-inputs':{const c=hubState.comparison;showArtifactOutput(null,'Inputs and pinned plans',{baseline:{input:c.before.input,plan:c.beforePlan},comparison:{input:c.after.input,plan:c.afterPlan}});break;}
   case 'compare-node':{const row=hubState.comparison.activations[Number(d.nodeIndex)];showArtifactOutput(null,`${row.nodeId} · output comparison`,{baseline:row.before?.outputs,comparison:row.after?.outputs});break;}
   case 'view-report':await openEvidence(d.report);break;
   case 'compare-report':await compareEvidence(d.report);break;
   case 'inspect-evidence-row':{const row=reportRows(hubState.report)[Number(d.evidenceRow)];showArtifactOutput(null,`${row.case} · recorded evidence`,row.raw||row);break;}
   case 'export-report':{const report=hubState.report,blob=new Blob([JSON.stringify(report.document,null,2)],{type:'application/json'}),url=URL.createObjectURL(blob),link=document.createElement('a');link.href=url;link.download=`${report.kind}-${report.id.slice(0,12)}.json`;link.click();setTimeout(()=>URL.revokeObjectURL(url),1000);break;}
  }
 }catch(err){if(err.name!=='AbortError')message(err.message,true)}finally{button.disabled=false}
});
