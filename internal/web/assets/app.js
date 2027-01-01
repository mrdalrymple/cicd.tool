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
// A commit SHA, which links to its source where the host has one.
function commitReference(sha, url) {
  const code = element('code', '', shortSHA(sha));
  code.title = sha;
  if (!url) return code;
  const open = element('a', 'source-link');
  open.href = url;
  open.target = '_blank';
  open.rel = 'noopener noreferrer';
  open.title = code.title = 'Open commit ' + sha + ' in new tab';
  open.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14 3h7v7"></path><path d="M10 14 21 3"></path><path d="M21 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h6"></path></svg>';
  open.prepend(code);
  return open;
}
// What names a commit: its message and then its SHA.
function commitLine(sha, message, url) {
  return [element('span', '', message || 'Commit'), ' ', commitReference(sha, url)];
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
// How the reader looks at each build, by run, so that it is kept when a build is
// left and opened again: the stage and step shown, whether the page still
// follows the build (paused when only scrolling stopped that), and the scroll
// place in each output.
const views = new Map();
// Stage logs by run and stage, so that they are not fetched again.
const stageLogs = new Map();
// The phases whose output can be read while they run. One runs at a time.
const livePhases = ['container_setup', 'stage_run'];
const stepTitles = [['container_setup', 'Agent'], ['inbox_transfer', 'Inbox'], ['stage_run', 'Logs'], ['output_stashing', 'Outbox']];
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
function setStatusIcon(icon, status, label = statusLabel(status)) {
  if (icon.dataset.status === String(status) && icon.title === label) return;
  icon.dataset.status = String(status);
  icon.className = 'build-icon build-icon-' + (statusShapes[status] ? status : 'none');
  icon.title = label;
  icon.setAttribute('role', 'img');
  icon.setAttribute('aria-label', label);
  icon.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + circle + (statusShapes[status] || '') + '</svg>';
}
function statusLabel(status) {
  if (status === 'pending') return 'Not started';
  return !status ? 'Not run' : status[0].toUpperCase() + status.slice(1);
}
function statusIcon(status) {
  const icon = element('span');
  setStatusIcon(icon, status);
  return icon;
}
function setBuildIcon(icon, status) {
  setStatusIcon(icon, status, status ? 'Latest build: ' + status : 'No build');
}
const isSet = value => value && !value.startsWith('0001-'); // Unset times arrive as the year-one zero value.
function timing(started, finished) {
  if (!isSet(started)) return '';
  return 'Started ' + new Date(started).toLocaleString() +
    (isSet(finished) ? ' | Finished ' + new Date(finished).toLocaleString() : '');
}
function duration(milliseconds) {
  const seconds = Math.max(0, Math.floor(milliseconds / 1000));
  if (seconds < 60) return (seconds || '<1') + 's';
  const pad = value => String(value).padStart(2, '0');
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return minutes + 'm ' + pad(seconds % 60) + 's';
  return Math.floor(minutes / 60) + 'h ' + pad(minutes % 60) + 'm';
}
// How far the server's clock is ahead of this one, in milliseconds.
let clockAhead = 0;
// Shows how long something took, or counts on while it runs.
function showTime(node, started, finished, running) {
  if (running && isSet(started)) {
    node.dataset.since = started;
    node.textContent = duration(Date.now() + clockAhead - new Date(started));
    return;
  }
  delete node.dataset.since;
  node.textContent = isSet(started) && isSet(finished) ? duration(new Date(finished) - new Date(started)) : '';
}
setInterval(() => {
  if (document.hidden) return;
  for (const node of document.querySelectorAll('[data-since]')) showTime(node, node.dataset.since, '', true);
}, 1000);
// Draws a part of a page again only if what it shows has changed.
function redraw(node, value, draw) {
  const text = JSON.stringify(value) || '';
  if (node.drawnFrom === text) return;
  node.drawnFrom = text;
  node.replaceChildren(...draw());
}
// Strip terminal color codes, which would otherwise show as noise.
function plainText(text) { return text.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, ''); }
const broken = part => part.status === 'failed' || part.status === 'interrupted';
const phaseOf = (stage, name) => (stage.Phases || []).find(phase => phase.name === name) || {name, status: ''};
// The step of a stage worth looking at: what went wrong, or what has output to
// read. Moving files takes a moment, so it is not shown by itself.
function stepToShow(stage) {
  const phases = stage.Phases || [];
  const phase = phases.find(broken) || phases.find(phase => livePhases.includes(phase.name) && phase.status === 'running');
  if (phase) return phase.name;
  return ['running', 'pending'].includes(stage.Status) && phaseOf(stage, 'stage_run').status === 'pending' ? 'container_setup' : 'stage_run';
}
// The stage to show while the page follows a build. It never goes back to an
// earlier stage because nothing runs for a moment, or because the build ended.
function stageToShow(stages, current) {
  const shown = stages.find(stage => stage.Name === current);
  const running = stage => stage.Status === 'running';
  const started = stage => !['', 'pending', 'skipped'].includes(stage.Status || '');
  return stages.find(stage => broken({status: stage.Status})) ||
    (shown && running(shown) ? shown : stages.find(running)) ||
    (shown && started(shown) ? shown : stages.findLast(started)) || stages[0];
}
// How builds are drawn: as a list of stages or as a flow. This browser
// remembers what the reader chose.
const styleKey = '__COMMAND__-build-style';
let buildStyle = 'list';
try {
  if (localStorage.getItem(styleKey) === 'flow') buildStyle = 'flow';
} catch (cause) { /* Without storage, the choice lasts as long as the page. */ }
// A toggle in the place that a page with builds has for it. It is made of radio
// buttons, for the keyboard and for screen readers.
const stylePlace = document.getElementById('build-style');
if (stylePlace) {
  stylePlace.className = 'build-style';
  stylePlace.setAttribute('role', 'radiogroup');
  const name = element('span', '', 'Style'), toggle = element('span', 'style-toggle');
  name.id = 'build-style-name';
  stylePlace.setAttribute('aria-labelledby', name.id);
  stylePlace.append(name, toggle);
  for (const [value, title] of [['list', 'List'], ['flow', 'Flow']]) {
    const label = element('label');
    const radio = element('input');
    Object.assign(radio, {type: 'radio', name: 'build-style', autocomplete: 'off', value, checked: value === buildStyle});
    radio.addEventListener('change', () => {
      buildStyle = value;
      try { localStorage.setItem(styleKey, buildStyle); } catch (cause) { /* As above. */ }
      for (const card of document.querySelectorAll('.build-card')) card.restyle();
    });
    label.append(radio, element('span', '', title));
    toggle.append(label);
  }
}
// The stages as a list. Stages arrive in dependency order, with ties broken by
// name.
function stageList(choose) {
  const node = element('ol', 'stage-list');
  node.setAttribute('aria-label', 'Stages');
  let stages = [];
  let buttons = new Map();
  return {node, recentre() {}, draw(build, view) {
    stages = build.stages;
    if ([...buttons.keys()].join('\n') !== stages.map(stage => stage.Name).join('\n')) {
      buttons = new Map(stages.map(({Name: name}) => {
        const button = element('button', 'stage-select');
        button.type = 'button';
        const time = element('span', 'metadata step-time');
        const icon = statusIcon();
        button.append(element('span', 'stage-name', name), time, icon);
        button.addEventListener('click', () => choose(name, stepToShow(stages.find(stage => stage.Name === name))));
        return [name, {button, time, icon}];
      }));
      node.replaceChildren(...[...buttons.values()].map(({button}) => {
        const item = element('li');
        item.append(button);
        return item;
      }));
    }
    for (const stage of stages) {
      const {button, time, icon} = buttons.get(stage.Name);
      button.setAttribute('aria-pressed', String(stage.Name === view.stage));
      setStatusIcon(icon, stage.Status);
      showTime(time, stage.StartedAt, stage.FinishedAt, stage.Status === 'running');
    }
  }};
}
// The sizes of a flow in pixels: a block is two sides and a middle, with the
// agent below all three. Its lines are calculated from these, so the styles
// take them from here too.
const flowSize = {side: 36, middle: 168, top: 48, agent: 26, gap: 48, rowGap: 24, dot: 22, edge: 10, room: 24, bend: 64, tightBend: 24};
// The dots at the ends of a flow. No stage can have such a name.
const flowStart = '/start', flowEnd = '/end';
// Where everything in a flow goes. A stage is one column after the last stage it
// needs. A line that passes a column has a lane of its own there, so that it
// never runs through a block. Rows may be fractions. The start and the end are
// halfway up the stages they connect to. They move out towards the sides of the
// available width, with the stages in the middle. The arrows to and from the
// packages start and end at the very sides, so they have room to bend.
function flowLayout(stages, available) {
  const columns = new Map([[flowStart, 0]]);
  for (const stage of stages) {
    columns.set(stage.Name, 1 + Math.max(0, ...stage.Needs.map(name => columns.get(name) || 0)));
  }
  const last = Math.max(...columns.values());
  columns.set(flowEnd, last + 1);
  const needed = new Set(stages.flatMap(stage => stage.Needs));
  const links = [];
  for (const stage of stages) {
    for (const source of stage.Needs.length ? stage.Needs : [flowStart]) links.push([source, stage.Name]);
  }
  for (const stage of stages) if (!needed.has(stage.Name)) links.push([stage.Name, flowEnd]);
  if (!stages.length) links.push([flowStart, flowEnd]);
  // Each place, stages before lanes, with the places that lead to it.
  const places = new Map([...columns].map(([key, column]) => [key, {key, column, row: 0, from: []}]));
  const lines = new Map();
  for (const [source, target] of links) {
    let before = source;
    for (let column = columns.get(source) + 1; column <= columns.get(target); column++) {
      const key = column === columns.get(target) ? target : source + '/' + column;
      if (!places.has(key)) places.set(key, {key, column, row: 0, from: [], lane: true});
      const line = before + '>' + key;
      if (!lines.has(line)) {
        lines.set(line, {from: before, to: key, targets: []});
        places.get(key).from.push(before);
      }
      lines.get(line).targets.push(target);
      before = key;
    }
  }
  const middle = keys => keys.reduce((sum, key) => sum + places.get(key).row, 0) / (keys.length || 1);
  for (let column = 1; column <= last; column++) {
    const here = [...places.values()].filter(place => place.column === column);
    const wanted = new Map(here.map(place => [place, middle(place.from)]));
    let free = 0;
    for (const place of here.sort((a, b) => wanted.get(a) - wanted.get(b))) {
      place.row = Math.max(free, wanted.get(place));
      free = place.row + 1;
    }
  }

  const size = flowSize, block = 2 * size.side + size.middle, height = size.top + size.agent;
  // The arrows bend less only where that saves the diagram from scrolling.
  const bare = 2 * (size.edge + size.dot + size.gap) + last * (block + size.gap) - (last ? size.gap : 0);
  const spare = Math.floor((available - bare) / 2);
  const bend = spare < size.tightBend ? size.bend : Math.min(size.bend, spare);
  const slack = Math.max(0, spare - bend);
  const side = size.edge + bend + size.dot + size.gap;
  const width = bare + 2 * (bend + slack);
  const start = places.get(flowStart), end = places.get(flowEnd);
  start.row = middle(stages.filter(stage => !stage.Needs.length).map(stage => stage.Name));
  end.row = middle(end.from);
  let lowest = 0;
  for (const place of places.values()) {
    place.y = size.room + size.top / 2 + place.row * (height + size.rowGap); // Of its lines.
    if (place === start || place === end) continue;
    place.x = side + slack + (place.column - 1) * (block + size.gap);
    place.end = place.x + block;
    lowest = Math.max(lowest, place.y + (place.lane ? 0 : height - size.top / 2));
  }
  start.x = size.edge + size.dot / 2 + bend + Math.round(slack / 3);
  end.x = width - start.x;
  const arrows = [size.edge + size.dot / 2, width - size.edge - size.dot / 2];
  lowest = Math.max(lowest, start.y + size.dot / 2, end.y + size.dot / 2);
  return {places, lines: [...lines.values()], arrows, width, height: Math.ceil(lowest + size.room)};
}
const arrowIn = '<path d="M4 12h12"></path><path d="m11 7 5 5-5 5"></path><path d="M20 5v14"></path>';
const arrowOut = '<path d="M4 5v14"></path><path d="M8 12h12"></path><path d="m15 7 5 5-5 5"></path>';
function flowArrow(shape) {
  const arrow = element('span', 'flow-arrow');
  arrow.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' + shape + '</svg>';
  return arrow;
}
// The state a box of a stage shows. Nothing of a kept stage ran here, yet it is
// done. What went wrong outside all steps shows in the middle.
function boxState(stage, phase) {
  if (stage.KeptFrom) return 'kept';
  const own = phaseOf(stage, phase).status;
  if (phase === 'stage_run' && broken({status: stage.Status}) && !(stage.Phases || []).some(broken)) return stage.Status;
  return own || 'pending';
}
// The stages as a flow from left to right: a start dot, which the package
// inbox above leads to, a block for each stage, and an end dot, which leads to
// the package outbox below. It has its full size as soon as the stages are known,
// and only its colors, icons and times change after that.
function stageFlow(choose) {
  const node = element('div', 'flow');
  node.setAttribute('role', 'group');
  node.setAttribute('aria-label', 'Flow of the build');
  const plan = element('div', 'flow-plan');
  node.append(plan);
  const calm = matchMedia('(prefers-reduced-motion: reduce)');
  let drawnFrom = '', layout, blocks, lines, end;
  let latest; // What was drawn last, to draw it again in another width.
  let centred; // The stage last moved into view.

  function put(part, x, y, width, height) {
    Object.assign(part.style, {left: x + 'px', top: y + 'px', width: width + 'px', height: height + 'px'});
    plan.append(part);
    return part;
  }
  function box(className, onClick) {
    const button = element('button', 'flow-box ' + className);
    button.type = 'button';
    button.addEventListener('click', onClick);
    return button;
  }
  function block(name) {
    const {side, middle, top, agent} = flowSize;
    const {x, y} = layout.places.get(name);
    const group = put(element('div', 'flow-block'), x, y - top / 2, 2 * side + middle, top + agent);
    group.setAttribute('role', 'group');
    group.setAttribute('aria-label', 'Stage ' + name);
    const parts = new Map();
    // In the order they run, which is also the order of the keyboard.
    for (const [phase, title] of stepTitles) {
      const button = box('flow-' + phase, () => choose(name, phase));
      const icon = statusIcon(), time = element('span', 'flow-time');
      if (phase === 'inbox_transfer') button.append(flowArrow(arrowIn), icon);
      if (phase === 'output_stashing') button.append(flowArrow(arrowOut), icon);
      if (phase === 'stage_run') button.append(icon, element('span', 'flow-name', name), time);
      const label = element('span', 'flow-label', title);
      if (phase === 'container_setup') button.append(icon, label, time);
      parts.set(phase, {button, icon, time, label, title});
      group.append(button);
    }
    return parts;
  }
  function build(stages) {
    layout = flowLayout(stages, node.clientWidth);
    plan.replaceChildren();
    plan.style.width = layout.width + 'px';
    plan.style.height = layout.height + 'px';
    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
    svg.setAttribute('width', layout.width);
    svg.setAttribute('height', layout.height);
    svg.setAttribute('aria-hidden', 'true');
    plan.append(svg);
    const line = (path, targets) => {
      const part = document.createElementNS(svg.namespaceURI, 'path');
      part.setAttribute('d', path);
      svg.append(part);
      return {part, targets};
    };
    const {dot, gap} = flowSize;
    const start = layout.places.get(flowStart), finish = layout.places.get(flowEnd);
    lines = layout.lines.map(({from, to, targets}) => {
      const a = layout.places.get(from), b = layout.places.get(to);
      if (a === start && b === finish) return line(`M${a.x} ${a.y}H${b.x}`, targets);
      // However far out the ends are, their lines part only next to the stages.
      const left = a === start ? b.x - gap : a.end, right = b === finish ? a.end + gap : b.x;
      const half = (left + right) / 2;
      // Lines that share a part are drawn from that end, so that their dashes meet.
      if (b === finish) return line(`M${b.x} ${b.y}H${right}C${half} ${b.y} ${half} ${a.y} ${left} ${a.y}`, targets);
      return line(`M${a === start ? a.x : left} ${a.y}H${left}C${half} ${a.y} ${half} ${b.y} ${right} ${b.y}` + (b.lane ? 'H' + b.end : ''), targets);
    });
    // The arrows from the inbox above, and to the outbox below. They bend into
    // the direction of the flow at the dots.
    const [from, to] = layout.arrows, left = start.x - dot / 2, right = finish.x + dot / 2, bottom = layout.height - 1;
    lines.push(line(`M${from} 0Q${from} ${start.y} ${left} ${start.y}`, [flowStart]),
      line(`M${right} ${finish.y}Q${to} ${finish.y} ${to} ${bottom}`, [flowEnd]));
    for (const [path, target] of [[`M${left - 7} ${start.y - 5}L${left} ${start.y}L${left - 7} ${start.y + 5}`, flowStart],
      [`M${to - 5} ${bottom - 7}L${to} ${bottom}L${to + 5} ${bottom - 7}`, flowEnd]]) {
      const head = line(path, [target]);
      head.part.classList.add('flow-head');
      lines.push(head);
    }
    const begin = put(element('span', 'flow-start'), start.x - dot / 2, start.y - dot / 2, dot, dot);
    begin.title = 'Start';
    blocks = new Map(stages.map(stage => [stage.Name, block(stage.Name)]));
    const holder = put(element('span', 'flow-end'), finish.x - dot / 2, finish.y - dot / 2, dot, dot);
    end = statusIcon();
    holder.append(end);
    centred = undefined;
  }
  function paint({button}, state, pressed, label) {
    button.dataset.state = state;
    button.setAttribute('aria-pressed', String(pressed));
    button.title = label;
    button.setAttribute('aria-label', label);
  }
  // Moves sideways only, and only in its own frame.
  function centre(name) {
    const place = layout.places.get(name);
    node.scrollTo({left: (place.x + place.end - node.clientWidth) / 2, behavior: centred === undefined || calm.matches ? 'instant' : 'smooth'});
  }
  // Brings the running stage back after the reader scrolled away from it.
  const recentre = () => { centred = undefined; };
  function draw(shown, view) {
    latest = [shown, view];
    const {stages, run} = shown;
    const signature = node.clientWidth + JSON.stringify(stages.map(stage => [stage.Name, stage.Needs]));
    if (signature !== drawnFrom) {
      drawnFrom = signature;
      build(stages);
    }
    const reached = new Set([flowStart]);
    for (const stage of stages) {
      if (stage.KeptFrom || !['', 'pending', 'skipped'].includes(phaseOf(stage, 'inbox_transfer').status)) reached.add(stage.Name);
      for (const [phase, part] of blocks.get(stage.Name)) {
        const state = boxState(stage, phase);
        const status = state === 'kept' ? 'succeeded' : state;
        const label = state === 'kept' ? 'Kept from an earlier build' : statusLabel(status);
        paint(part, state, view.stage === stage.Name && view.phase === phase, stage.Name + ' | ' + part.title + ': ' + label);
        setStatusIcon(part.icon, status, label);
        // A skipped stage took no time.
        if (phase === 'stage_run') showTime(part.time, stage.Status === 'skipped' ? '' : stage.StartedAt, stage.FinishedAt, stage.Status === 'running');
        if (phase !== 'container_setup') continue;
        const {started_at: started, finished_at: finished} = phaseOf(stage, phase);
        part.label.textContent = state === 'kept' ? 'Kept' : part.title;
        showTime(part.time, started, finished, state === 'running');
      }
    }
    if (run.Status === 'succeeded') reached.add(flowEnd);
    for (const {part, targets} of lines) {
      const was = part.classList.contains('reached');
      // A trunk is solid as far as one of its lines is, so those go on top.
      if (part.classList.toggle('reached', targets.some(target => reached.has(target))) && !was) part.parentNode.append(part);
    }
    setStatusIcon(end, run.Status === 'running' ? 'pending' : run.Status, run.Status === 'running' ? 'The build has not ended' : 'Build ' + run.Status);
    // Follow the build sideways; leave the frame alone while the reader reads.
    const {stage} = view;
    // Nothing can be centred while the page still hides the build.
    if (stage && node.clientWidth && stage !== centred && (view.following || centred === undefined)) {
      centre(stage);
      centred = stage;
    }
  }
  new ResizeObserver(() => { if (latest) draw(...latest); }).observe(node);
  return {node, recentre, draw};
}
// Where a stage ran, if the server says. This is for whoever runs the
// installation, so it may move from here to a view of their own.
function hostText(host) {
  if (!host) return '';
  return [['Machine', host.machine], ['Docker context', host.docker_context], ['Container', host.container],
    ['Cluster', host.cluster], ['Namespace', host.namespace], ['Pod', host.pod]]
    .filter(([, value]) => value).map(([name, value]) => name + ': ' + value).join(' | ');
}
// The stages of a build, in one of the styles, and one step of one of them.
// Everything keeps its place and size while the build runs; update changes only
// what is different.
function stageBrowser(runID, style) {
  if (!views.has(runID)) views.set(runID, {following: true, paused: false, stage: '', phase: '', places: new Map()});
  const view = views.get(runID);
  const isFlow = style === 'flow';
  const container = element('div', isFlow ? 'build-flow' : 'build-stages');
  const selector = isFlow ? stageFlow(choose) : stageList(choose);
  const detail = element('section', 'stage-detail');
  const heading = element('h4');
  const headingName = element('span');
  const headingIcon = statusIcon();
  heading.append(headingName, headingIcon);
  const times = element('p', 'metadata stage-times');
  const bar = element('div', 'step-bar');
  const follow = element('button', 'follow-live', 'Follow live');
  follow.type = 'button';
  follow.title = 'Show the running step again, and its newest output';
  const panel = element('div', 'step-panel');
  const info = element('div', 'step-info');
  const log = element('pre', 'step-log');
  log.tabIndex = 0;
  log.setAttribute('aria-label', 'Output');
  panel.append(info, log);
  const steps = new Map();
  for (const [name, title] of isFlow ? [] : stepTitles) {
    const button = element('button', 'step-select');
    button.type = 'button';
    const icon = statusIcon();
    const time = element('span', 'metadata step-time');
    button.append(icon, element('span', '', title), time);
    button.addEventListener('click', () => choose(view.stage, name));
    steps.set(name, {button, icon, time});
    bar.append(button);
  }
  bar.append(follow);
  // The boxes of a flow are its steps, so what is shown is named here instead.
  if (isFlow) bar.prepend(heading);
  detail.append(...(isFlow ? [bar] : [heading, times, bar]), panel);
  container.append(selector.node, detail);

  let build;
  let stages = [];
  let running = false;
  const loading = new Map(); // By stage, the state whose logs are being fetched.
  const failures = new Map(); // By stage, why its logs could not be loaded.
  let drawnLog = '';
  let drawnText = '';
  let polling = false;
  const shown = () => stages.find(stage => stage.Name === view.stage);
  const keyOf = stage => runID + '/' + stage.Name;
  const urlOf = stage => '__BASE_PATH__/api/runs/' + encodeURIComponent(runID) + '/stages/' + encodeURIComponent(stage.Name) + '/logs';
  const isLive = (stage, phase) => stage && livePhases.includes(phase) && phaseOf(stage, phase).status === 'running';
  const place = () => {
    const key = view.stage + '/' + view.phase;
    // The end is what matters of a log that grows or that says what went wrong.
    if (!view.places.has(key)) view.places.set(key, {top: 0, atEnd: running || broken(phaseOf(shown(), view.phase))});
    return view.places.get(key);
  };
  const keepPlace = () => { log.scrollTop = place().atEnd ? log.scrollHeight : place().top; };

  // The reader takes over, until they ask to follow the build again.
  function choose(stage, phase) {
    view.following = view.paused = false;
    view.stage = stage;
    view.phase = phase;
    draw();
  }
  follow.addEventListener('click', () => {
    view.following = true;
    view.paused = false;
    selector.recentre();
    draw();
    if (!shown()) return;
    place().atEnd = true;
    keepPlace();
    log.focus({preventScroll: true});
  });
  log.addEventListener('scroll', () => {
    if (!log.clientHeight || !drawnText) return;
    const now = place();
    now.top = log.scrollTop;
    now.atEnd = log.scrollHeight - log.scrollTop - log.clientHeight < 40;
    if (!running) return;
    // Scrolling away from the end also stops the page from moving on to
    // another step; scrolling back undoes just that.
    if (view.following && !now.atEnd) {
      view.following = false;
      view.paused = true;
      drawFollow();
    } else if (view.paused && now.atEnd) {
      view.following = true;
      view.paused = false;
      draw();
    }
  });
  new ResizeObserver(() => { if (shown()) keepPlace(); }).observe(log);

  // Its place is reserved, so that nothing moves when it appears.
  function drawFollow() { follow.style.visibility = running && !view.following ? 'visible' : 'hidden'; }
  function drawInfo(stage, phase) {
    const host = phase.name === 'container_setup' ? hostText(stage.Host) : '';
    // A failed phase shows its own error; repeat the stage's only if it says more.
    const reported = (stage.Phases || []).some(phase => phase.error && (stage.Error || '').endsWith(phase.error));
    const stageError = reported ? '' : stage.Error;
    const output = phase.name === 'output_stashing' ? stage.OutputHash : '';
    redraw(info, [stage.Name, phase, stage.Status, stageError, stage.KeptFrom, output, host], () => {
      const when = timing(phase.started_at, phase.finished_at);
      const parts = [element('p', 'metadata', phaseLabel(phase.name) + (when ? ' | ' + when : ''))];
      if (host) parts.push(element('p', 'metadata', host));
      if (phase.detail) parts.push(element('p', '', phase.detail));
      if (phase.error) parts.push(element('p', phase.status === 'interrupted' ? 'metadata' : 'stage-phase-error', phase.status === 'interrupted' ? phase.error : 'Error: ' + phase.error));
      if (stageError) parts.push(element('p', stage.Status === 'interrupted' ? 'metadata' : 'stage-phase-error', stage.Status === 'interrupted' ? stageError : 'Stage error: ' + stageError));
      if (stage.KeptFrom) {
        const kept = element('p', 'metadata', 'Kept from ');
        kept.append(runLink(stage.KeptFrom), '. The stage did not run again; its logs are there.');
        parts.push(kept);
      }
      if (output) parts.push(element('p', 'metadata', 'Output ' + output));
      return parts;
    });
  }
  // Why there is no output to read.
  function emptyNote(stage, phase, known) {
    if (phase.status === 'skipped' || stage.Status === 'skipped') return 'Skipped.';
    if (phase.status === 'pending' || stage.Status === 'pending') return running ? 'This step has not started.' : 'This step did not run.';
    if (failures.has(keyOf(stage))) return 'Could not load the output: ' + failures.get(keyOf(stage)) + '. Trying again...';
    if (!known) return 'Loading output...';
    if (phase.status === 'running') return livePhases.includes(phase.name) ? 'Waiting for output...' : 'The output appears when this step finishes.';
    return 'No output recorded.';
  }
  function drawLog() {
    const stage = shown();
    const phase = phaseOf(stage, view.phase);
    const known = stageLogs.get(keyOf(stage));
    const text = known ? plainText(known.logs[phase.name] || '') : '';
    log.dataset.note = emptyNote(stage, phase, known);
    const id = keyOf(stage) + '/' + phase.name;
    // Output that only grew is added to, which keeps a selection in it.
    if (id === drawnLog && drawnText && text.startsWith(drawnText)) {
      if (text.length > drawnText.length) log.append(text.slice(drawnText.length));
    } else if (id !== drawnLog || text !== drawnText) {
      log.textContent = text;
    }
    drawnLog = id;
    drawnText = text;
    keepPlace();
  }
  function draw() {
    // A build that ran nothing still has a flow, from its inbox to its outbox.
    detail.hidden = !stages.length;
    if (!stages.length) {
      selector.draw(build, view);
      return;
    }
    if (view.following || !shown()) {
      const stage = stageToShow(stages, view.stage);
      view.stage = stage.Name;
      view.phase = stepToShow(stage);
      if (running && view.following) place().atEnd = true;
    }
    selector.draw(build, view);
    drawFollow();
    const stage = shown();
    headingName.textContent = stage.Name + (isFlow ? ' | ' + stepTitles.find(([name]) => name === view.phase)[1] : '');
    setStatusIcon(headingIcon, isFlow && !stage.KeptFrom ? boxState(stage, view.phase) : stage.Status);
    times.textContent = timing(stage.StartedAt, stage.FinishedAt);
    for (const [name, step] of steps) {
      const phase = phaseOf(stage, name);
      step.button.setAttribute('aria-pressed', String(name === view.phase));
      setStatusIcon(step.icon, phase.status);
      showTime(step.time, phase.started_at, phase.finished_at, phase.status === 'running');
    }
    drawInfo(stage, phaseOf(stage, view.phase));
    drawLog();
    load(stage);
    poll();
  }
  // Fetches a stage's whole output after one of its phases changed. What was
  // there stays until the answer arrives.
  async function load(stage) {
    if (['pending', 'skipped'].includes(stage.Status)) return;
    const key = keyOf(stage);
    const signature = JSON.stringify([stage.Status, stage.Phases]);
    if (stageLogs.get(key)?.signature === signature || loading.get(key) === signature) return;
    loading.set(key, signature);
    // The server shares answers for a second. The state keeps this one apart
    // from an answer given before the phase ended, or before another server
    // took the stage over, which the detail says.
    const state = [stage.Status, ...(stage.Phases || []).map(phase =>
      phase.status + (phase.status === 'running' ? phase.detail || '' : ''))].join('-');
    let failure;
    try {
      const data = await getJSON(urlOf(stage) + '?state=' + encodeURIComponent(state));
      if (loading.get(key) !== signature) return; // The stage has moved on.
      stageLogs.set(key, {signature, logs: data.logs || {}, next: data.next || {}});
      failures.delete(key);
    } catch (cause) {
      if (loading.get(key) !== signature) return;
      failure = cause;
      failures.set(key, cause.message);
    }
    if (failure) {
      setTimeout(() => {
        if (loading.get(key) === signature) loading.delete(key);
        if (container.isConnected) draw();
      }, idlePace);
    } else {
      loading.delete(key);
    }
    if (container.isConnected && shown()?.Name === stage.Name) drawLog();
  }
  // Adds the output of the step that is shown, as long as it runs.
  async function poll() {
    if (polling || !isLive(shown(), view.phase)) return;
    polling = true;
    for (;;) {
      await new Promise(resolve => setTimeout(resolve, activePace * (0.9 + Math.random() * 0.2)));
      const stage = shown(), phase = view.phase;
      if (!container.isConnected || !isLive(stage, phase)) break;
      const known = stageLogs.get(keyOf(stage));
      if (document.hidden || !known) continue;
      const after = known.next[phase] || 0;
      let data;
      try {
        data = await getJSON(urlOf(stage) + '?phase=' + phase + '&after=' + after);
      } catch (cause) {
        continue; // The build's own updates report a server that does not answer.
      }
      // The whole output may have arrived meanwhile.
      if (stageLogs.get(keyOf(stage)) !== known || (known.next[phase] || 0) !== after) continue;
      known.next[phase] = data.next;
      if (!data.text) continue;
      let text = (known.logs[phase] || '') + data.text;
      if (text.length > maxLiveLog) text = '[earlier output truncated]\n' + text.slice(text.indexOf('\n', text.length - maxLiveLog) + 1);
      known.logs[phase] = text;
      if (shown() && shown().Name === stage.Name && view.phase === phase) drawLog();
    }
    polling = false;
  }
  return {node: container, selector: selector.node, update(newBuild) {
    build = newBuild;
    stages = build.stages;
    running = build.run.Status === 'running';
    container.hidden = !stages.length && !isFlow;
    draw();
  }};
}
async function getJSON(url) {
  const response = await fetch(url);
  if (!response.ok) {
    const failure = new Error('Request failed (' + response.status + ')');
    failure.status = response.status;
    throw failure;
  }
  // Small differences are only the time the answer took.
  const ahead = Date.parse(response.headers.get('Date')) - Date.now();
  clockAhead = Math.abs(ahead) > 3000 ? ahead : 0;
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
// The place of a package that a build is to publish, as big as what replaces it.
function packagePlaceholder(item, isRunning) {
  const row = element('li', 'unpublished');
  row.append(element('strong', '', item.name), element('p', 'metadata',
    (isRunning ? 'Not published yet' : 'Not published') + ' | Signing profile: ' + item.profile));
  return row;
}
// What a build published, and the places of what it has not, by name, so that
// a package appears where its place was.
function outboxRows(build, isRunning) {
  const rows = [...build.outbox.map(item => [item.name, packageItem(item, false)]),
    ...build.unpublished.map(item => [item.name, packagePlaceholder(item, isRunning)])];
  return rows.sort(([a], [b]) => a < b ? -1 : a > b ? 1 : 0).map(([, row]) => row);
}
const inboxRows = build => build.inbox.map(item => packageItem(item, true));
const noneConsumed = 'No packages consumed.';
const nonePublished = isRunning => isRunning ? 'Nothing published yet.' : 'No packages published.';
// A list of packages; none says what it means when there are none.
function packageRows(rows, none) {
  if (!rows.length) return element('p', 'metadata', none);
  const list = element('ul', 'package-list');
  list.append(...rows);
  return list;
}
function packageSection(title, rows, none) {
  const section = element('section');
  section.append(element('h4', '', title), packageRows(rows, none));
  return section;
}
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

// The effective identity of a build, and everything it was calculated from.
function identitySection(run) {
  const section = element('section', 'identity');
  section.append(element('h4', '', 'Effective identity'), element('code', '', run.EffectiveIdentity));
  const inputs = run.Inputs;
  if (!inputs) {
    section.append(element('p', 'metadata', 'What it was calculated from was not recorded for this build.'));
    return section;
  }
  section.append(element('p', 'metadata', 'The SHA-256 of these inputs. A build with the same ones is reused instead of built again.'));
  const list = element('dl');
  const add = (name, ...value) => {
    const content = element('dd');
    content.append(...value);
    list.append(element('dt', '', name), content);
  };
  add('Repository', inputs.repository + '\nThe ID of this build\'s repository.');
  add('Commit', inputs.commit);
  if (inputs.build_version) add('Build version', inputs.build_version);
  if (inputs.promotion) {
    add('Promoted build', inputs.promotion.build);
    add('Promoted to profile', inputs.promotion.profile);
  }
  for (const item of inputs.packages || []) add('Package ' + item.alias, item.package + '\n' + item.digest);
  if (!inputs.packages) add('Packages', 'None');
  for (const item of inputs.signing || []) {
    add('Signing ' + item.id, [['Profile', item.profile], ['Certificate', item.certificate], ['Fingerprint', item.fingerprint],
      ['Signer', item.signer], ['Platform', item.platform], ['Directory', item.directory], ['Command', item.command],
      ['Adds', (item.adds || []).join(', ')]].filter(([, value]) => value).map(([name, value]) => name + ': ' + value).join('\n'));
  }
  if (inputs.rebuild) add('Rebuild', inputs.rebuild + '\nThis run\'s own ID, which makes a requested rebuild different from every other build.');
  add('Format version', String(inputs.version));
  section.append(list, element('p', 'metadata', 'The commit covers everything in the repository, such as the pipeline and its Dockerfiles. ' +
    'Not part of the identity: the control repo\'s revision, credentials, and the version labels that packages were asked for by.'));
  return section;
}
// One line saying how a build is doing. Why it failed is told below its stages.
function resultText(run, stages) {
  if (run.Status === 'running') {
    const active = stages.filter(stage => stage.Status === 'running').map(stage => stage.Name);
    const done = stages.filter(stage => !['running', 'pending'].includes(stage.Status)).length;
    return 'Running' + (active.length ? ' ' + active.join(', ') : '') +
      (stages.length ? ' | ' + done + ' of ' + stages.length + ' stages done' : '');
  }
  return run.Status[0].toUpperCase() + run.Status.slice(1);
}
// What was special about how a build came about.
function buildNotes(run) {
  const notes = [];
  if (run.Promotion) {
    const promoted = element('p', '', 'Promotion "' + run.Promotion + '" of build ');
    promoted.append(runLink(run.PromotedRun));
    if (run.Tag) promoted.append(', started by tag ' + run.Tag);
    notes.push(promoted);
  }
  if (run.ReusedRun) {
    const [before, after] = run.Promotion ? ['Nothing was run: ', ' had promoted that build the same way.'] :
      run.Status === 'failed' ? ['Not run: the same inputs already failed in ', '.'] :
      ['Reused the outputs of ', ', which built the same inputs. Nothing was built.'];
    const reused = element('p', 'metadata', before);
    reused.append(runLink(run.ReusedRun), after);
    notes.push(reused);
  }
  if (run.RebuildReason) notes.push(element('p', 'metadata', 'Rebuilt on request: ' + run.RebuildReason));
  return notes;
}
// What to know about a build that went wrong, beyond its result line.
function failureNotes(run) {
  // An interrupted build did not fail, so nothing about it is shown as an error.
  const interrupted = run.Status === 'interrupted';
  const notes = [];
  if (run.Failure) {
    const summary = failureSummary(run.Failure);
    notes.push(element('p', interrupted ? '' : 'build-error', summary[0].toUpperCase() + summary.slice(1)), element('p', 'metadata', failureAdvice(run)));
  }
  if (run.Error && !interrupted) notes.push(element('p', 'build-error', 'Build error: ' + run.Error));
  if (run.Failure && run.Failure.excerpt) {
    const output = element('details');
    output.append(element('summary', '', interrupted ? 'End of the output' : 'End of the failed output'), element('pre', '', run.Failure.excerpt));
    notes.push(output);
  }
  if (run.PassedOnRetry) {
    const passed = element('p', 'metadata', 'Passed on retry: ');
    passed.append(runLink(run.PassedOnRetry),
      ' built the same inputs successfully, so this failure did not come from the inputs.');
    notes.push(passed);
  }
  return notes;
}
// One build, as shown below a commit and on its own page, in the order things
// happen: what it takes, its stages, and what it makes. What can appear or grow
// while it runs comes below its stages, so that they stay where they are. Under
// its commit, whose message is above it, it links to its own page instead of
// repeating that.
function buildCard(id, underCommit) {
  const card = element('article', 'build-card');
  const heading = element('h3', 'build-commit');
  const line = element('div', 'build-line');
  const name = element('span', 'build-id', 'Build ');
  if (underCommit) {
    const link = runLink(id);
    link.title = 'Open this build\'s page';
    name.append(link);
  } else {
    name.append(id);
  }
  const icon = statusIcon();
  const result = element('span', 'build-result');
  const resultLabel = element('span', 'build-state');
  const resultTime = element('span', 'metadata');
  result.append(element('strong', '', 'Status:'), icon, resultLabel, resultTime);
  line.append(name, result);
  const metadata = element('p', 'metadata');
  const [notes, failure, links] = [element('div'), element('div'), element('div', 'build-links')];
  const [inbox, outbox] = [element('div', 'packages'), element('div', 'packages')];
  const unknownFlow = element('p', 'metadata', 'This build was recorded without the order of its stages, so the Flow style cannot draw it.');
  let style, browser, shown;
  // Draws the stages in the chosen style, or as a list when a stage was recorded
  // by a version that did not record what it needs.
  function drawStages(build) {
    const known = build.stages.every(stage => stage.Needs);
    const wanted = known ? buildStyle : 'list';
    if (wanted !== style) {
      const before = browser;
      browser = stageBrowser(id, wanted);
      if (before) before.node.replaceWith(browser.node);
      else unknownFlow.after(browser.node);
      style = wanted;
      // A flow ends in the packages it makes, so they come before the panel.
      (style === 'flow' ? browser.selector : failure).after(outbox);
    }
    unknownFlow.hidden = known || buildStyle !== 'flow';
    browser.update(build);
  }
  card.restyle = () => { if (shown) drawStages(shown); };
  if (!underCommit) card.append(heading);
  card.append(line, metadata, notes, inbox, unknownFlow, failure, outbox, links);
  card.update = build => {
    shown = build;
    const run = build.run;
    const isRunning = run.Status === 'running';
    setStatusIcon(icon, run.Status);
    resultLabel.textContent = resultLabel.title = resultText(run, build.stages);
    resultLabel.classList.toggle('build-error', run.Status === 'failed');
    showTime(resultTime, run.StartedAt, run.FinishedAt, isRunning);
    redraw(heading, [build.commit_message, run.Commit, build.commit_url], () =>
      commitLine(run.Commit, build.commit_message, build.commit_url));
    const times = timing(run.StartedAt, run.FinishedAt);
    metadata.textContent = (run.Version ? 'Version: ' + run.Version + ' | ' : '') + 'Trigger: ' + run.Trigger +
      ' | Attempts: ' + run.Attempts + (times ? ' | ' + times : '');
    redraw(notes, [run.Promotion, run.PromotedRun, run.Tag, run.ReusedRun, run.RebuildReason, run.Status === 'failed'], () => buildNotes(run));
    drawStages(build);
    redraw(failure, [run.Status, run.Promotion, run.Failure, run.Error, run.PassedOnRetry], () => failureNotes(run));
    redraw(inbox, build.inbox, () => [packageSection('Package inbox', inboxRows(build), noneConsumed)]);
    redraw(outbox, [build.outbox, build.unpublished, isRunning], () => [packageSection('Package outbox', outboxRows(build, isRunning), nonePublished(isRunning))]);
    redraw(links, [build.release_tags, run.Commit, build.release_tag_error, build.link_error, build.commit_message_error, run.EffectiveIdentity, run.Inputs], () => {
      const parts = [];
      if (build.release_tags) parts.push(releaseHint(build));
      if (build.release_tag_error) parts.push(element('p', 'build-error', 'Release tags are unavailable: ' + build.release_tag_error));
      if (build.link_error) parts.push(element('p', 'build-error', 'Commit links are unavailable: ' + build.link_error));
      if (build.commit_message_error) parts.push(element('p', 'build-error', 'The commit message is unavailable: ' + build.commit_message_error));
      if (run.EffectiveIdentity) parts.push(identitySection(run));
      return parts;
    });
  };
  return card;
}
// Shows builds in a container, newest first. A card stays the same element for
// as long as its build is shown, so nothing in it moves or loses its place
// when another part changes.
function showBuilds(container, builds, underCommit) {
  const existing = new Map();
  for (const card of container.children) existing.set(card.dataset.run, card);
  let position = container.firstElementChild;
  for (const build of builds) {
    const id = build.run.ID;
    let card = existing.get(id);
    existing.delete(id);
    if (!card) {
      card = buildCard(id, underCommit);
      card.dataset.run = id;
    }
    if (card === position) position = position.nextElementSibling;
    else container.insertBefore(card, position);
    const text = JSON.stringify(build);
    if (card.shownBuild === text) continue;
    card.shownBuild = text;
    card.update(build); // Once in the page, where logs can be scrolled.
  }
  for (const card of existing.values()) card.remove();
}
// How a build came about, in a word or two.
function buildKind(run) {
  if (run.Promotion) return 'Promotion ' + run.Promotion;
  if (run.ReusedRun) return run.Status === 'failed' ? 'Not run again' : 'Reused';
  if (run.RebuildReason) return 'Rebuild';
  return run.Trigger ? run.Trigger[0].toUpperCase() + run.Trigger.slice(1) : '';
}
// The builds of one commit, one of which is shown at a time. They are tabs,
// newest first, or a wheel to spin when there are more than fit: by its arrows,
// by dragging, with the mouse wheel or with the arrow keys.
function buildPicker(container) {
  const picker = element('div', 'build-picker');
  picker.hidden = true;
  const turn = (text, label, by) => {
    const button = element('button', 'build-turn', text);
    button.type = 'button';
    button.title = label;
    button.setAttribute('aria-label', label);
    button.addEventListener('click', () => step(by));
    return button;
  };
  const newer = turn('\u2039', 'Newer build', -1), older = turn('\u203a', 'Older build', 1);
  const strip = element('div', 'build-strip');
  strip.setAttribute('role', 'tablist');
  strip.setAttribute('aria-label', 'Builds of this commit, newest first');
  const count = element('span', 'metadata build-count');
  const panel = element('div');
  panel.id = 'build-panel';
  picker.append(newer, strip, older, count);
  container.append(picker, panel);

  let builds = [];
  let tabs = new Map(); // By run, the parts of its tab that change.
  let picked = ''; // The run the reader chose, or '' for the newest.
  let drawn = ''; // The run whose card is shown.
  let toNewest = false; // The reader asked for the build that comes next.
  let pending; // The card of a build that is being spun past is not drawn.
  const ids = () => builds.map(build => build.run.ID);
  const current = () => picked || (builds.length ? builds[0].run.ID : '');
  const isWheel = () => picker.classList.contains('wheel');
  const calm = matchMedia('(prefers-reduced-motion: reduce)');

  function drawCard() {
    clearTimeout(pending);
    pending = undefined;
    const build = builds.find(build => build.run.ID === current());
    drawn = build ? build.run.ID : '';
    showBuilds(panel, build ? [build] : [], true);
  }
  function choose(id, spinning) {
    picked = id === ids()[0] ? '' : id;
    mark();
    centre(!calm.matches);
    clearTimeout(pending);
    if (id === drawn) {
      pending = undefined;
      return;
    }
    // A shorter card must not pull the tabs away from under the pointer.
    panel.style.minHeight = panel.offsetHeight + 'px';
    if (spinning) pending = setTimeout(drawCard, 150);
    else drawCard();
  }
  function step(by) {
    const all = ids(), at = all.indexOf(current());
    const next = Math.min(all.length - 1, Math.max(0, at + by));
    if (next !== at) choose(all[next], true);
    return next !== at;
  }
  function mark() {
    const id = current(), at = ids().indexOf(id);
    for (const [run, {tab}] of tabs) {
      tab.setAttribute('aria-selected', String(run === id));
      tab.tabIndex = run === id ? 0 : -1;
    }
    if (tabs.has(id)) panel.setAttribute('aria-labelledby', tabs.get(id).tab.id);
    count.textContent = (at + 1) + ' of ' + builds.length;
    newer.disabled = at <= 0;
    older.disabled = at >= builds.length - 1;
  }
  function centre(smooth) {
    const shown = tabs.get(current());
    if (!shown || !isWheel()) return;
    const {tab} = shown;
    strip.scrollTo({left: tab.offsetLeft + tab.offsetWidth / 2 - strip.clientWidth / 2, behavior: smooth ? 'smooth' : 'instant'});
    bend();
  }
  // Lays the tabs around a wheel seen from its edge. Only what is inside a tab
  // moves, so the strip scrolls as if it were flat.
  function bend() {
    const wheel = isWheel();
    const middle = strip.scrollLeft + strip.clientWidth / 2;
    for (const {tab, face} of tabs.values()) {
      if (!wheel) {
        face.style.transform = face.style.opacity = tab.style.zIndex = tab.style.pointerEvents = '';
        continue;
      }
      const width = tab.offsetWidth, away = (tab.offsetLeft + width / 2 - middle) / width;
      const angle = away * 0.42, radius = width / 0.42;
      const hidden = Math.abs(angle) > 1.45;
      // Still there for the keyboard, which may jump to it.
      tab.style.pointerEvents = hidden ? 'none' : '';
      if (hidden) {
        face.style.opacity = '0';
        continue;
      }
      tab.style.zIndex = String(100 - Math.round(Math.abs(away) * 10));
      face.style.opacity = String(Math.max(0.15, Math.cos(angle)));
      face.style.transform = 'perspective(60rem) translate3d(' + (radius * Math.sin(angle) - away * width) + 'px,0,' +
        radius * (Math.cos(angle) - 1) * 0.35 + 'px) rotateY(' + angle + 'rad)';
    }
  }
  // The tabs that fit stay tabs.
  function fit() {
    const first = tabs.values().next().value;
    if (picker.hidden || !first || !picker.clientWidth) return;
    picker.classList.toggle('wheel', tabs.size * first.tab.offsetWidth > picker.clientWidth);
    centre(false);
    bend();
  }
  function drawTabs() {
    if ([...tabs.keys()].join() !== ids().join()) {
      const focused = [...tabs].find(([, {tab}]) => tab === document.activeElement)?.[0];
      const before = tabs;
      tabs = new Map(ids().map(id => {
        if (before.has(id)) return [id, before.get(id)];
        const tab = element('button', 'build-tab');
        tab.type = 'button';
        tab.id = 'build-tab-' + id;
        tab.title = 'Build ' + id;
        tab.setAttribute('role', 'tab');
        tab.setAttribute('aria-controls', panel.id);
        const face = element('span', 'build-face');
        const icon = statusIcon();
        const text = element('span');
        const when = element('span', 'build-when');
        const kind = element('span', 'metadata build-kind');
        const kindName = element('span'), time = element('span');
        kind.append(kindName, ' ', time);
        text.append(when, kind);
        face.append(icon, text);
        tab.append(face);
        tab.addEventListener('click', () => choose(id));
        return [id, {tab, face, icon, when, kindName, time}];
      }));
      strip.replaceChildren(...[...tabs.values()].map(({tab}) => tab));
      if (focused && tabs.has(focused)) tabs.get(focused).tab.focus({preventScroll: true});
    }
    for (const {run} of builds) {
      const {icon, when, kindName, time} = tabs.get(run.ID);
      setStatusIcon(icon, run.Status);
      when.textContent = new Date(run.StartedAt).toLocaleString([], {month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit'});
      kindName.textContent = buildKind(run);
      showTime(time, run.StartedAt, run.FinishedAt, run.Status === 'running');
    }
  }

  strip.addEventListener('keydown', event => {
    const all = ids(), at = all.indexOf(current());
    const to = {ArrowLeft: at - 1, ArrowRight: at + 1, Home: 0, End: all.length - 1}[event.key];
    if (to === undefined) return;
    event.preventDefault();
    if (!all[to] || to === at) return;
    choose(all[to], true);
    tabs.get(all[to]).tab.focus({preventScroll: true});
  });
  // The mouse wheel turns the wheel, unless it was scrolling the page when the
  // pointer came over it, or has reached the last build.
  let pageScrolled = 0, turned = 0;
  window.addEventListener('scroll', () => { pageScrolled = Date.now(); }, {passive: true});
  strip.addEventListener('wheel', event => {
    if (!isWheel() || event.ctrlKey || Date.now() - pageScrolled < 300) return;
    const delta = (Math.abs(event.deltaX) > Math.abs(event.deltaY) ? event.deltaX : event.deltaY) * (event.deltaMode ? 30 : 1);
    const at = ids().indexOf(current());
    if (delta < 0 ? at <= 0 : at >= builds.length - 1) return;
    event.preventDefault();
    turned = Math.sign(turned) === Math.sign(delta) ? turned + delta : delta;
    // One build for a notch of a mouse wheel, which a touchpad sends in parts.
    if (Math.abs(turned) >= 60) {
      step(Math.sign(turned));
      turned = 0;
    }
  }, {passive: false});
  // Dragging and swiping move the strip; letting go picks what is in the middle.
  let drag, touching = false, swiped = false, settling;
  function settle() {
    swiped = false;
    const middle = strip.scrollLeft + strip.clientWidth / 2;
    const distance = ({tab}) => Math.abs(tab.offsetLeft + tab.offsetWidth / 2 - middle);
    const [id] = [...tabs].reduce((best, next) => distance(next[1]) < distance(best[1]) ? next : best);
    choose(id);
  }
  function settleSoon() {
    clearTimeout(settling);
    settling = setTimeout(() => { if (swiped && !touching && isWheel()) settle(); }, 150);
  }
  strip.addEventListener('scroll', () => {
    bend();
    if (swiped) settleSoon();
  }, {passive: true});
  strip.addEventListener('touchstart', () => { touching = true; }, {passive: true});
  strip.addEventListener('touchmove', () => { swiped = true; }, {passive: true});
  for (const end of ['touchend', 'touchcancel']) {
    strip.addEventListener(end, () => { touching = false; if (swiped) settleSoon(); }, {passive: true});
  }
  strip.addEventListener('pointerdown', event => {
    if (event.pointerType !== 'touch' && event.button === 0 && isWheel()) drag = {x: event.clientX, left: strip.scrollLeft, moved: false};
  });
  strip.addEventListener('pointermove', event => {
    if (!drag) return;
    const by = event.clientX - drag.x;
    if (!drag.moved && Math.abs(by) < 6) return;
    if (!drag.moved) {
      // From here on this is no click on a tab.
      drag.moved = true;
      strip.setPointerCapture(event.pointerId);
      strip.classList.add('dragging');
    }
    strip.scrollTo({left: drag.left - by, behavior: 'instant'});
  });
  for (const end of ['pointerup', 'pointercancel']) {
    strip.addEventListener(end, () => {
      const moved = drag && drag.moved;
      drag = undefined;
      strip.classList.remove('dragging');
      if (moved) settle();
    });
  }
  new ResizeObserver(fit).observe(picker);

  return {
    show(newBuilds) {
      const before = current();
      builds = newBuilds;
      const all = ids();
      if (picked && !all.includes(picked)) picked = '';
      // A new build takes over, unless the reader is reading this one.
      if (!picked && before && before !== all[0] && all.includes(before)) {
        const view = views.get(before);
        if (!toNewest && view && !view.following) picked = before;
        toNewest = false;
      }
      picker.hidden = builds.length < 2;
      const role = picker.hidden ? 'removeAttribute' : 'setAttribute';
      panel[role]('role', 'tabpanel');
      const changed = tabs.size !== all.length || before !== current();
      drawTabs();
      mark();
      if (changed) fit();
      if (!pending) drawCard();
    },
    // Show the next build that starts, whatever is being read.
    followNewest() { toNewest = true; picked = ''; },
    reset() {
      clearTimeout(pending);
      pending = undefined;
      builds = [];
      tabs = new Map();
      picked = drawn = '';
      toNewest = false;
      picker.hidden = true;
      strip.replaceChildren();
      panel.replaceChildren();
      panel.style.minHeight = '';
    }
  };
}
