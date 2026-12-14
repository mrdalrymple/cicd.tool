// Shared by the pages that show builds.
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
// Remembers the chosen stage of each run, so reloading builds keeps it.
const selectedStages = new Map();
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
  running: '<path d="M12 7v5l3 2"></path>'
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
function stageSection(title, stage, phaseName) {
  const phase = (stage.Phases || []).find(candidate => candidate.name === phaseName);
  const section = element('details', 'stage-section');
  const status = phase ? phase.status : '';
  const summary = element('summary', '', title);
  summary.append(statusIcon(status));
  section.append(summary);
  section.open = phaseName === 'stage_run' || status === 'failed';
  if (!phase) return section;
  section.append(element('p', 'metadata', phaseLabel(phase.name) +
    (timing(phase.started_at, phase.finished_at) ? ' | ' + timing(phase.started_at, phase.finished_at) : '')));
  if (phase.detail) section.append(element('p', '', phase.detail));
  if (phase.error) section.append(element('pre', 'stage-phase-error', 'Error: ' + phase.error));
  return section;
}
async function showStage(detail, runID, stage) {
  const sections = {
    container_setup: stageSection('Agent', stage, 'container_setup'),
    inbox_transfer: stageSection('Inbox', stage, 'inbox_transfer'),
    stage_run: stageSection('Logs', stage, 'stage_run'),
    output_stashing: stageSection('Outbox', stage, 'output_stashing')
  };
  const heading = element('h4', '', stage.Name);
  heading.append(statusIcon(stage.Status));
  detail.replaceChildren(heading);
  const times = timing(stage.StartedAt, stage.FinishedAt);
  if (times) detail.append(element('p', 'metadata', times));
  // A failed phase shows its own error; repeat the stage's only if it says more.
  const reported = (stage.Phases || []).some(phase => phase.error && (stage.Error || '').endsWith(phase.error));
  if (stage.Error && !reported) detail.append(element('p', 'stage-phase-error', 'Stage error: ' + stage.Error));
  if (stage.OutputHash) sections.output_stashing.append(element('p', 'metadata', 'Output ' + stage.OutputHash));
  detail.append(...Object.values(sections));
  const loading = element('p', 'metadata', 'Loading logs...');
  sections.stage_run.append(loading);
  try {
    const data = await getJSON('/api/runs/' + encodeURIComponent(runID) +
      '/stages/' + encodeURIComponent(stage.Name) + '/logs');
    // Another stage may have been selected meanwhile; these nodes are then detached.
    loading.remove();
    for (const [name, section] of Object.entries(sections)) {
      // Strip terminal color codes, which would otherwise show as noise.
      const text = (data.logs[name] || '').replace(/\x1b\[[0-9;?]*[A-Za-z]/g, '');
      if (text) section.append(element('pre', '', text));
      else if (name === 'stage_run') section.append(element('p', 'metadata', 'No log output recorded.'));
    }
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
    selectedStages.set(runID, stage.Name);
    for (const [name, button] of buttons) button.setAttribute('aria-pressed', String(name === stage.Name));
    showStage(detail, runID, stage);
  };
  // Stages arrive in dependency order, with ties broken by name.
  stages.forEach(stage => {
    const item = element('li');
    const button = element('button', 'stage-select');
    button.type = 'button';
    button.append(element('span', '', stage.Name), statusIcon(stage.Status));
    button.addEventListener('click', () => select(stage));
    buttons.set(stage.Name, button);
    item.append(button);
    list.append(item);
  });
  container.append(list, detail);
  select(stages.find(stage => stage.Name === selectedStages.get(runID)) ||
    stages.find(stage => stage.Status === 'failed') || stages[0]);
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
// A package a build consumed or published.
function packageItem(item, consumed) {
  const row = element('li');
  const name = element('strong', '', item.name + (item.selector ? '@' + item.selector : ''));
  row.append(name);
  const details = element('p', 'metadata');
  details.append((consumed ? 'As ' + item.alias + ' | ' : '') + shortDigest(item.digest));
  row.append(details);
  if (!consumed) return row;
  const source = element('p', 'metadata', 'Built by ');
  if (item.producer_exists) {
    const link = element('a', '', 'build ' + item.producer_run_id);
    link.href = '/runs/' + encodeURIComponent(item.producer_run_id);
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
function buildCard(build, linkToPage) {
  const card = element('article');
  const heading = element('h3');
  if (linkToPage) {
    const link = element('a', '', build.run.ID);
    link.href = '/runs/' + encodeURIComponent(build.run.ID);
    link.title = 'Open this build\'s page';
    heading.append(link);
  } else {
    heading.append(build.run.ID);
  }
  heading.append(statusIcon(build.run.Status));
  const source = element('p', 'metadata', 'Commit ');
  source.append(commitReference(build.run.Commit, build.commit_url));
  const times = timing(build.run.StartedAt, build.run.FinishedAt);
  const metadata = element('p', 'metadata', 'Trigger: ' + build.run.Trigger +
    ' | Attempts: ' + build.run.Attempts + (times ? ' | ' + times : ''));
  card.append(heading, source, metadata);
  if (build.run.Error) card.append(element('p', 'build-error', 'Build error: ' + build.run.Error));
  if (build.run.EffectiveIdentity) card.append(element('p', '', 'Effective identity: ' + build.run.EffectiveIdentity));
  const packages = element('div', 'package-columns');
  packages.append(packageColumn('Package inbox', build.inbox, true),
    packageColumn('Package outbox', build.outbox, false));
  card.append(packages);
  if (build.stages.length) card.append(stageBrowser(build.run.ID, build.stages));
  return card;
}
