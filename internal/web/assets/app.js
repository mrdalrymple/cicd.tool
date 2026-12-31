// Shared by the pages that show builds.
// The path of this page on the server: without the base path it may be served
// under.
function pagePath() {
  const base = '__BASE_PATH__', path = location.pathname;
  return base && (path === base || path.startsWith(base + '/')) ? path.slice(base.length) : path;
}
function shortSHA(sha) { return sha ? sha.slice(0, 12) : ''; }
// "sha256:" and the first 12 characters.
function shortDigest(digest) { return digest.slice(0, 19); }
// A commit SHA, followed by a link to its source where the host has one.
function commitReference(sha, url) {
  const reference = element('span');
  const code = element('code', '', shortSHA(sha));
  code.title = sha;
  reference.append(code);
  if (url) {
    const open = element('a', 'source-link');
    open.href = url;
    open.target = '_blank';
    open.rel = 'noopener noreferrer';
    open.title = 'Open commit source in new tab';
    open.setAttribute('aria-label', 'Open commit source in new tab');
    open.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14 3h7v7"></path><path d="M10 14 21 3"></path><path d="M21 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h6"></path></svg>';
    reference.append(open);
  }
  return reference;
}
function phaseLabel(name) {
  return ({
    container_setup: 'Container setup (image/Dockerfile)',
    inbox_transfer: 'Inbox artifact transfer',
    stage_run: 'Build steps',
    output_stashing: 'Stage output stashing',
    artifact_stashing: 'Artifact stashing'
  })[name] || name.replaceAll('_', ' ');
}
// What the reader chose, so that redrawing a build keeps it.
const selectedStages = new Map();
const openSections = new Map();
// Stage logs by run and stage, so that redrawing does not fetch them again.
const stageLogs = new Map();
// The phases whose output can be read while they run. One runs at a time.
const livePhases = ['container_setup', 'stage_run'];
// How much of a running phase's output a page keeps, as the server does.
const maxLiveLog = 1 << 20;
// How often a page asks again, in milliseconds.
const activePace = 2000;
const idlePace = 10000;
// Asks for a URL repeatedly while the tab is visible, and calls onData when the
// answer changes. pace(data) is the wait before the next request; 0 ends it.
function watch(url, pace, onData, onError) {
  let previous;
  let timer;
  let stopped = false;
  let sequence = 0;
  let wait = activePace;
  async function ask() {
    clearTimeout(timer);
    const request = ++sequence;
    try {
      const data = await getJSON(url);
      // A newer request or stop() overtook this one.
      if (stopped || request !== sequence) return;
      const text = JSON.stringify(data);
      wait = pace(data);
      if (text !== previous) {
        previous = text;
        onData(data);
      }
    } catch (cause) {
      if (stopped || request !== sequence) return;
      previous = undefined;
      wait = cause.status === 404 ? 0 : idlePace;
      onError(cause);
    }
    // Spread out, so that many watchers do not all ask at once.
    if (wait && !document.hidden) timer = setTimeout(ask, wait * (0.9 + Math.random() * 0.2));
  }
  function visibility() {
    if (document.hidden) clearTimeout(timer);
    else if (wait) ask();
  }
  document.addEventListener('visibilitychange', visibility);
  ask();
  return {
    // Ask now and report the answer even if it has not changed.
    refresh() {
      previous = undefined;
      wait = activePace;
      ask();
    },
    stop() {
      stopped = true;
      clearTimeout(timer);
      document.removeEventListener('visibilitychange', visibility);
    }
  };
}
function element(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text) node.textContent = text;
  return node;
}
const circle = '<circle cx="12" cy="12" r="9"></circle>';
const statusShapes = {
  succeeded: '<path d="m8 12 3 3 5-6"></path>',
  failed: '<path d="m9 9 6 6M15 9l-6 6"></path>',
  running: '<path d="M12 7v5l3 2"></path>',
  interrupted: '<path d="M10 9v6M14 9v6"></path>',
  queued: '<path d="M8 12h.01M12 12h.01M16 12h.01"></path>'
};
// Any other status (none, pending, skipped) shows as an empty circle.
function setStatusIcon(icon, status, label) {
  icon.className = 'build-icon build-icon-' + (statusShapes[status] ? status : 'none');
  icon.title = label;
  icon.setAttribute('role', 'img');
  icon.setAttribute('aria-label', label);
  icon.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + circle + (statusShapes[status] || '') + '</svg>';
}
function statusIcon(status) {
  const icon = element('span');
  const label = !status || status === 'pending' ? 'Not run' : status[0].toUpperCase() + status.slice(1);
  setStatusIcon(icon, status, label);
  return icon;
}
function setBuildIcon(icon, status) {
  setStatusIcon(icon, status, status ? 'Latest build: ' + status : 'No build');
}
function timing(started, finished) {
  // Unset times arrive as the year-one zero value.
  const isSet = value => value && !value.startsWith('0001-');
  if (!isSet(started)) return '';
  return 'Started ' + new Date(started).toLocaleString() +
    (isSet(finished) ? ' | Finished ' + new Date(finished).toLocaleString() : '');
}
function stageSection(title, runID, stage, phaseName) {
  const phase = (stage.Phases || []).find(candidate => candidate.name === phaseName);
  const section = element('details', 'stage-section');
  const status = phase ? phase.status : '';
  const summary = element('summary', '', title);
  summary.append(statusIcon(status));
  section.append(summary);
  const key = runID + '/' + stage.Name + '/' + phaseName;
  section.open = openSections.has(key) ? openSections.get(key) : phaseName === 'stage_run' ||
    (livePhases.includes(phaseName) && status === 'running') || status === 'failed' || status === 'interrupted';
  // The click comes before the section toggles.
  summary.addEventListener('click', () => openSections.set(key, !section.open));
  if (!phase) return section;
  section.append(element('p', 'metadata', phaseLabel(phase.name) +
    (timing(phase.started_at, phase.finished_at) ? ' | ' + timing(phase.started_at, phase.finished_at) : '')));
  if (phase.detail) section.append(element('p', '', phase.detail));
  if (phase.error) section.append(phase.status === 'interrupted' ? element('p', 'metadata', phase.error) :
    element('pre', 'stage-phase-error', 'Error: ' + phase.error));
  return section;
}
// Strip terminal color codes, which would otherwise show as noise.
function plainText(text) { return text.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, ''); }
function logOutput(key, name, text) {
  const output = element('pre', '', text);
  output.dataset.scroll = key + '/' + name;
  return output;
}
// Adds a running phase's output to its section as it comes, until the section
// is no longer shown: a build is drawn again when one of its phases ends. known
// is the stage's entry in stageLogs. The end stays in view unless the reader
// scrolled away from it.
async function followLogs(section, key, url, known, phase) {
  const follower = known.follower = {phase};
  let output = section.querySelector('[data-scroll]');
  const toEnd = () => { if (output && known.atEnd !== false) output.scrollTop = output.scrollHeight; };
  section.addEventListener('toggle', toEnd);
  // Scrolling does not bubble. Without a height the section is closed.
  section.addEventListener('scroll', () => {
    if (!output || !output.clientHeight) return;
    known.top = output.scrollTop;
    known.atEnd = output.scrollHeight - output.scrollTop - output.clientHeight < 40;
  }, true);
  requestAnimationFrame(toEnd);
  for (;;) {
    await new Promise(resolve => setTimeout(resolve, activePace * (0.9 + Math.random() * 0.2)));
    if (!section.isConnected || known.follower !== follower) return;
    if (document.hidden) continue;
    let data;
    try {
      data = await getJSON(url + '?phase=' + phase + '&after=' + (known.next[phase] || 0));
    } catch (cause) {
      continue; // The build's own updates report a server that does not answer.
    }
    if (known.follower !== follower) return;
    known.next[phase] = data.next;
    if (!data.text) continue;
    const before = known.logs[phase] || '';
    let text = before + data.text;
    if (text.length > maxLiveLog) text = '[earlier output truncated]\n' + text.slice(text.indexOf('\n', text.length - maxLiveLog) + 1);
    known.logs[phase] = text;
    if (!output) {
      section.querySelector('[data-waiting]')?.remove();
      section.append(output = logOutput(key, phase, ''));
    }
    if (output.clientHeight) known.atEnd = output.scrollHeight - output.scrollTop - output.clientHeight < 40;
    if (text.length === before.length + data.text.length) output.append(plainText(data.text));
    else output.textContent = plainText(text);
    toEnd();
  }
}
function showLogs(sections, key, stage, logs) {
  const running = (stage.Phases || []).find(phase => phase.name === 'stage_run');
  const status = running ? running.status : '';
  for (const [name, section] of Object.entries(sections)) {
    const text = plainText(logs[name] || '');
    if (text) {
      section.append(logOutput(key, name, text));
    } else if (name === 'stage_run' && status !== 'skipped') {
      const waiting = status === 'pending' || status === 'running';
      const note = element('p', 'metadata', waiting ? 'Output appears here while the build steps run.' : 'No log output recorded.');
      note.dataset.waiting = '';
      section.append(note);
    }
  }
}
async function showStage(detail, runID, stage) {
  const sections = {
    container_setup: stageSection('Agent', runID, stage, 'container_setup'),
    inbox_transfer: stageSection('Inbox', runID, stage, 'inbox_transfer'),
    stage_run: stageSection('Logs', runID, stage, 'stage_run'),
    output_stashing: stageSection('Outbox', runID, stage, 'output_stashing')
  };
  const heading = element('h4', '', stage.Name);
  heading.append(statusIcon(stage.Status));
  detail.replaceChildren(heading);
  const times = timing(stage.StartedAt, stage.FinishedAt);
  if (times) detail.append(element('p', 'metadata', times));
  // A failed phase shows its own error; repeat the stage's only if it says more.
  const reported = (stage.Phases || []).some(phase => phase.error && (stage.Error || '').endsWith(phase.error));
  if (stage.Error && !reported) detail.append(stage.Status === 'interrupted' ? element('p', 'metadata', stage.Error) :
    element('p', 'stage-phase-error', 'Stage error: ' + stage.Error));
  if (stage.KeptFrom) {
    const kept = element('p', 'metadata', 'Kept from ');
    kept.append(runLink(stage.KeptFrom), '. The stage did not run again; its logs are there.');
    detail.append(kept);
  }
  if (stage.OutputHash) sections.output_stashing.append(element('p', 'metadata', 'Output ' + stage.OutputHash));
  detail.append(...Object.values(sections));
  const key = runID + '/' + stage.Name;
  // Logs change only when a phase does, except those being followed.
  const signature = JSON.stringify([stage.Status, stage.Phases]);
  const url = '__BASE_PATH__/api/runs/' + encodeURIComponent(runID) + '/stages/' + encodeURIComponent(stage.Name) + '/logs';
  const show = known => {
    showLogs(sections, key, stage, known.logs);
    const live = (stage.Phases || []).find(phase => livePhases.includes(phase.name) && phase.status === 'running');
    if (live) followLogs(sections[live.name], key, url, known, live.name);
  };
  const known = stageLogs.get(key);
  if (known && known.signature === signature) {
    show(known);
    return;
  }
  const loading = element('p', 'metadata', 'Loading logs...');
  sections.stage_run.append(loading);
  try {
    // The server shares answers for a second. The state keeps this one apart
    // from an answer given before the phase ended, or before another server
    // took the stage over, which the detail says.
    const state = [stage.Status, ...(stage.Phases || []).map(phase =>
      phase.status + (phase.status === 'running' ? phase.detail || '' : ''))].join('-');
    const data = await getJSON(url + '?state=' + encodeURIComponent(state));
    const fetched = {signature, logs: data.logs, next: data.next || {}};
    stageLogs.set(key, fetched);
    // Another stage may have been selected meanwhile; these nodes are then detached.
    loading.remove();
    show(fetched);
    // The whole output replaces what was followed; keep the reader's place.
    const output = known && known.follower && sections[known.follower.phase].querySelector('[data-scroll]');
    if (output) output.scrollTop = known.atEnd === false ? known.top : output.scrollHeight;
  } catch (cause) {
    loading.className = 'stage-phase-error';
    loading.textContent = 'Could not load logs: ' + cause.message;
  }
}
function stageBrowser(runID, stages) {
  const container = element('div', 'build-stages');
  const list = element('ol', 'stage-list');
  list.setAttribute('aria-label', 'Stages');
  const detail = element('section', 'stage-detail');
  const buttons = new Map();
  const select = stage => {
    for (const [name, button] of buttons) button.setAttribute('aria-pressed', String(name === stage.Name));
    showStage(detail, runID, stage);
  };
  // Stages arrive in dependency order, with ties broken by name.
  stages.forEach(stage => {
    const item = element('li');
    const button = element('button', 'stage-select');
    button.type = 'button';
    button.append(element('span', '', stage.Name), statusIcon(stage.Status));
    button.dataset.focus = runID + '/' + stage.Name;
    button.addEventListener('click', () => {
      selectedStages.set(runID, stage.Name);
      select(stage);
    });
    buttons.set(stage.Name, button);
    item.append(button);
    list.append(item);
  });
  container.append(list, detail);
  select(stages.find(stage => stage.Name === selectedStages.get(runID)) ||
    stages.find(stage => stage.Status === 'failed' || stage.Status === 'interrupted') ||
    stages.find(stage => stage.Status === 'running') || stages[0]);
  return container;
}
async function getJSON(url) {
  const response = await fetch(url);
  if (!response.ok) {
    const failure = new Error('Request failed (' + response.status + ')');
    failure.status = response.status;
    throw failure;
  }
  return response.json();
}
// The page of a package, or of one of its versions.
function packagePath(name, version) {
  const path = '__BASE_PATH__/packages/' + name.split('/').map(encodeURIComponent).join('/');
  return version ? path + '/versions/' + encodeURIComponent(version) : path;
}
// A package a build consumed or published.
function packageItem(item, consumed) {
  const row = element('li');
  const name = element('strong');
  const link = element('a', '', item.name + (item.selector ? '@' + item.selector : ''));
  link.href = packagePath(item.name, item.version);
  name.append(link);
  row.append(name);
  const details = element('p', 'metadata');
  details.append((consumed ? 'As ' + item.alias + ' | ' : '') + shortDigest(item.digest) +
    ' | Signing profile: ' + item.profile);
  row.append(details);
  if (!consumed) return row;
  const source = element('p', 'metadata', 'Built by ');
  if (item.producer_exists) {
    const link = element('a', '', 'build ' + item.producer_run_id);
    link.href = '__BASE_PATH__/runs/' + encodeURIComponent(item.producer_run_id);
    source.append(link);
  } else {
    source.append('a build whose record was deleted');
  }
  source.append(' from commit ', commitReference(item.commit, item.commit_url));
  row.append(source);
  return row;
}
function packageColumn(title, items, consumed) {
  const column = element('section');
  column.append(element('h4', '', title));
  if (!items.length) {
    column.append(element('p', 'metadata', consumed ? 'No packages consumed.' : 'No packages published.'));
    return column;
  }
  const list = element('ul', 'package-list');
  list.append(...items.map(item => packageItem(item, consumed)));
  column.append(list);
  return column;
}
// One build, as shown below a commit and on its own page.
// failureSummary describes where and how a run failed, as the CLI does.
function failureSummary(failure) {
  const where = [];
  if (failure.stage) where.push('stage ' + failure.stage);
  if (failure.step) {
    let step = 'step ' + failure.step;
    if (failure.command) step += ' (' + failure.command.trim().split('\n')[0] + ')';
    where.push(step);
  } else if (failure.phase) {
    where.push(failure.phase.replaceAll('_', ' '));
  }
  if (failure.exit_status) where.push('exit status ' + failure.exit_status);
  return failure.kind + (failure.kind === 'interrupted' ? '' : ' failure') + (where.length ? ' in ' + where.join(', ') : '');
}

// failureAdvice says whether running the same commit again can help.
function failureAdvice(run) {
  const failure = run.Failure;
  if (run.Promotion) {
    return 'The version was not released. Once the cause is fixed, retry the release tag. The stored outputs of the build are still used.';
  }
  if (failure.kind === 'build') {
    return 'The build\'s own steps failed. Building this commit again records the same failure without running ' +
      'anything. Fix the code, or, if the failure did not come from the code (a flaky test, a failed download, ' +
      'a server the build depends on), use "Build again anyway" on the commit and give the reason.';
  }
  if (failure.kind === 'interrupted') {
    return 'The server or command running this build stopped before it finished. The next build of this commit ' +
      'continues it, keeping the stages that had finished. A server does that by itself when it starts again.';
  }
  if (failure.kind === 'killed') {
    return 'A step was stopped (out of memory, a signal or a cancellation). Building this commit again runs it again.';
  }
  return 'This did not come from the build\'s own steps, so building this commit again may pass.';
}

function runLink(id) {
  const link = element('a', '', id);
  link.href = '__BASE_PATH__/runs/' + encodeURIComponent(id);
  return link;
}

// releaseHint says which tags release a build, for someone to push.
function releaseHint(build) {
  const hint = element('details');
  hint.append(element('summary', '', 'Release this build'),
    element('p', 'metadata', 'Push a tag to its commit. Released versions are locked to their commit.'));
  for (const release of build.release_tags) {
    hint.append(element('p', '', 'Promotion "' + release.promotion + '":'),
      element('pre', '', 'git tag ' + release.tag + ' ' + build.run.Commit + '\ngit push origin ' + release.tag));
  }
  return hint;
}

function buildCard(build, linkToPage) {
  const card = element('article');
  const heading = element('h3');
  if (linkToPage) {
    const link = element('a', '', build.run.ID);
    link.href = '__BASE_PATH__/runs/' + encodeURIComponent(build.run.ID);
    link.title = 'Open this build\'s page';
    heading.append(link);
  } else {
    heading.append(build.run.ID);
  }
  heading.append(statusIcon(build.run.Status));
  const source = element('p', 'metadata', 'Commit ');
  source.append(commitReference(build.run.Commit, build.commit_url));
  const times = timing(build.run.StartedAt, build.run.FinishedAt);
  const metadata = element('p', 'metadata', (build.run.Version ? 'Version: ' + build.run.Version + ' | ' : '') +
    'Trigger: ' + build.run.Trigger +
    ' | Attempts: ' + build.run.Attempts + (times ? ' | ' + times : ''));
  card.append(heading, source, metadata);
  if (build.run.Promotion) {
    const promoted = element('p', '', 'Promotion "' + build.run.Promotion + '" of build ');
    promoted.append(runLink(build.run.PromotedRun));
    if (build.run.Tag) promoted.append(', started by tag ' + build.run.Tag);
    card.append(promoted);
  }
  if (build.run.ReusedRun && build.run.Promotion) {
    const repeated = element('p', 'metadata', 'Nothing was run: ');
    repeated.append(runLink(build.run.ReusedRun), ' had promoted that build the same way.');
    card.append(repeated);
  } else if (build.run.ReusedRun && build.run.Status === 'failed') {
    const repeated = element('p', 'metadata', 'Not run: the same inputs already failed in ');
    repeated.append(runLink(build.run.ReusedRun), '.');
    card.append(repeated);
  } else if (build.run.ReusedRun) {
    const reused = element('p', 'metadata', 'Reused the outputs of ');
    reused.append(runLink(build.run.ReusedRun), ', which built the same inputs. Nothing was built.');
    card.append(reused);
  }
  if (build.run.RebuildReason) card.append(element('p', 'metadata', 'Rebuilt on request: ' + build.run.RebuildReason));
  // An interrupted build did not fail, so nothing about it is shown as an error.
  const interrupted = build.run.Status === 'interrupted';
  if (build.run.Failure) {
    const summary = failureSummary(build.run.Failure);
    card.append(interrupted ? element('p', '', summary[0].toUpperCase() + summary.slice(1)) :
      element('p', 'build-error', 'Failure: ' + summary),
      element('p', 'metadata', failureAdvice(build.run)));
    if (build.run.Failure.excerpt) {
      const output = element('details');
      output.append(element('summary', '', interrupted ? 'End of the output' : 'End of the failed output'), element('pre', '', build.run.Failure.excerpt));
      card.append(output);
    }
  }
  if (build.run.PassedOnRetry) {
    const passed = element('p', 'metadata', 'Passed on retry: ');
    passed.append(runLink(build.run.PassedOnRetry),
      ' built the same inputs successfully, so this failure did not come from the inputs.');
    card.append(passed);
  }
  if (build.release_tags) card.append(releaseHint(build));
  if (build.release_tag_error) card.append(element('p', 'build-error', 'Release tags are unavailable: ' + build.release_tag_error));
  if (build.link_error) card.append(element('p', 'build-error', 'Commit links are unavailable: ' + build.link_error));
  if (build.run.Error && !interrupted) card.append(element('p', 'build-error', 'Build error: ' + build.run.Error));
  if (build.run.EffectiveIdentity) card.append(element('p', '', 'Effective identity: ' + build.run.EffectiveIdentity));
  const packages = element('div', 'package-columns');
  packages.append(packageColumn('Package inbox', build.inbox, true),
    packageColumn('Package outbox', build.outbox, false));
  card.append(packages);
  if (build.stages.length) card.append(stageBrowser(build.run.ID, build.stages));
  return card;
}
// Draws builds into a container, newest first. Cards of unchanged builds are
// left alone, so their scroll positions and selections survive an update.
function showBuilds(container, builds, linkToPage) {
  const existing = new Map();
  for (const card of container.children) existing.set(card.dataset.run, card);
  let position = container.firstElementChild;
  for (const build of builds) {
    const text = JSON.stringify(build);
    const old = existing.get(build.run.ID);
    existing.delete(build.run.ID);
    let card = old;
    if (!old || old.dataset.build !== text) {
      card = buildCard(build, linkToPage);
      card.dataset.run = build.run.ID;
      card.dataset.build = text;
    }
    if (old && card !== old) {
      replaceKeepingPlace(old, card);
      if (position === old) position = card;
    }
    if (card === position) position = position.nextElementSibling;
    else container.insertBefore(card, position);
  }
  for (const card of existing.values()) card.remove();
}
function replaceKeepingPlace(old, card) {
  const scrolled = [...old.querySelectorAll('[data-scroll]')].map(node => [node.dataset.scroll, node.scrollTop]);
  const focused = old.contains(document.activeElement) && document.activeElement.dataset.focus;
  old.replaceWith(card);
  for (const [key, top] of scrolled) {
    const node = card.querySelector('[data-scroll="' + CSS.escape(key) + '"]');
    if (node) node.scrollTop = top;
  }
  if (focused) {
    const node = card.querySelector('[data-focus="' + CSS.escape(focused) + '"]');
    if (node) node.focus();
  }
}
