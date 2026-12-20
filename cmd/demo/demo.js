'use strict';

const $ = selector => document.querySelector(selector);
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
const name = id => 'Node ' + id.toUpperCase();
const cards = new Map();
let nodes = [], leader, stopped, ready, stable, busy = false, online = true;
let lastLeader, lastTerm, pending;

function eventLog(message, kind = '') {
  const entry = document.createElement('li');
  const stamp = document.createElement('time');
  stamp.dateTime = new Date().toISOString();
  stamp.textContent = new Date().toTimeString().slice(0, 8);
  entry.className = kind;
  entry.append(message, stamp);
  $('#log').prepend(entry);
  if ($('#log').children.length > 60) $('#log').lastChild.remove();
}

function notice(message, kind = '') {
  $('#notice').textContent = message;
  $('#notice').className = kind;
  $('#notice').hidden = !message;
}

function output(value, kind) {
  $('#result').textContent = value;
  $('#result').className = kind;
}

function card(n) {
  let el = cards.get(n.id);
  if (!el) {
    el = $('#node').content.firstElementChild.cloneNode(true);
    el.querySelector('h3 span').textContent = name(n.id);
    el.querySelector('.ports span b').textContent = n.http.split(':')[1];
    const port = n.resp.split(':')[1];
    const copy = el.querySelector('button');
    copy.querySelector('b').textContent = port;
    copy.setAttribute('aria-label', 'Copy redis-cli command for ' + name(n.id) + ', port ' + port);
    copy.onclick = async () => {
      const command = 'redis-cli -h 127.0.0.1 -p ' + port;
      try {
        await navigator.clipboard.writeText(command);
        eventLog('Copied ' + command, 'good');
      } catch {
        eventLog(command);
      }
    };
    cards.set(n.id, el);
    $('.nodes').append(el);
  }
  const role = n.ready ? n.state : n.running ? 'Connecting' : 'Stopped';
  el.dataset.role = role;
  el.querySelector('strong').textContent = role;
  el.querySelector('.commit').textContent = n.ready ? n.commit_index : '—';
  el.querySelector('.applied').textContent = n.ready ? n.applied_index : '—';
  $('#w-' + n.id).classList.toggle('on', !!leader && n.ready && n.leader === leader.id);
}

function controls() {
  $('#toggle').disabled = busy || !online || !(stable || stopped);
  $('#toggle span').textContent = stopped ? 'Restart ' + name(stopped.id) : 'Stop leader';
  $('#toggle use').setAttribute('href', stopped ? '#restart' : '#stop');
  $('#test').disabled = busy || !online || !stable;
  $('#write').disabled = $('#read').disabled = busy || !online || !ready;
}

function render(snapshot) {
  nodes = snapshot;
  const active = nodes.filter(n => n.ready);
  const leaders = active.filter(n => n.state === 'Leader');
  leader = leaders.length === 1 ? leaders[0] : undefined;
  stopped = nodes.find(n => !n.running);
  ready = leader && active.some(n => n.state === 'Follower' && n.leader === leader.id && n.term === leader.term);
  stable = ready && active.length === 3 && active.every(n => n.leader === leader.id && n.term === leader.term);
  const term = Math.max(0, ...active.map(n => n.term));
  $('#term').textContent = term || '—';
  $('#online').textContent = active.length + '/3';
  $('#health span').textContent = stable ? 'Healthy' : ready ? 'Degraded' : active.length < 2 ? 'No quorum' : 'Electing';
  $('#health').classList.toggle('good', !!stable);
  $('#summary').textContent = stable ? 'Write a key, stop the leader and read it back.' :
    ready ? 'Two nodes can still commit writes. Restart the missing node.' :
    stopped ? 'Waiting for a majority to elect a leader.' : 'Waiting for the three nodes to agree on a leader.';
  if (ready && (leader.id !== lastLeader || leader.term !== lastTerm)) {
    eventLog(name(leader.id) + ' elected leader for term ' + leader.term);
    lastLeader = leader.id;
    lastTerm = leader.term;
  }
  nodes.forEach(card);
  controls();
}

async function refresh() {
  if (!pending) {
    pending = fetch('/api/nodes', {signal: AbortSignal.timeout(4000)})
      .then(res => res.json())
      .then(data => {
        if (!online) eventLog('Console reconnected', 'good');
        online = true;
        render(data);
      })
      .catch(() => {
        if (online) eventLog('Lost connection to the launcher', 'error');
        online = false;
        $('#health span').textContent = 'Disconnected';
        $('#health').classList.remove('good');
        $('#summary').textContent = 'Showing the last snapshot. Check the demo process in your terminal.';
        controls();
      })
      .finally(() => { pending = undefined; });
  }
  return pending;
}

async function action(op, params = {}) {
  const res = await fetch('/api/action', {
    method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({op, ...params}), signal: AbortSignal.timeout(7500),
  });
  if (!res.ok) throw new Error((await res.text()).trim());
  return res.json();
}

async function perform(work) {
  if (busy) return;
  busy = true;
  controls();
  notice('');
  try {
    await work();
  } catch (err) {
    notice(err.message, 'error');
    eventLog(err.message, 'error');
  } finally {
    await refresh();
    busy = false;
    controls();
  }
}

async function inspect(op) {
  if (!$('#editor').reportValidity()) return;
  const key = $('#key').value;
  const value = $('#value').value;
  output('Waiting for a response…');
  try {
    const result = await action(op, op === 'write' ? {key, value} : {key});
    const via = ' via ' + name(result.node);
    if (op === 'write') {
      output('Committed' + via + ' · ' + key, 'good');
      eventLog('Wrote ' + key + via, 'good');
    } else {
      const message = result.missing ? 'Key not found' : JSON.stringify(result.value);
      output(message + ' · ' + name(result.node), result.missing ? '' : 'good');
      eventLog((result.missing ? 'Miss for ' : 'Read ') + key + via, result.missing ? 'warn' : 'good');
    }
  } catch (err) {
    output(err.message, 'error');
    throw err;
  }
}

async function until(check) {
  const deadline = Date.now() + 15000;
  do {
    await pause(250);
    await refresh();
    if (online && check()) return;
  } while (Date.now() < deadline);
  throw new Error('Timed out waiting for the cluster. Check the terminal logs.');
}

async function toggle(node, op) {
  await action(op, {node});
  eventLog(name(node) + (op === 'stop' ? ' stopped by the console' : ' restarted from disk'), op === 'stop' ? 'warn' : '');
}

// Use a fresh key for each run, leaving keys in the inspector untouched.
async function testFailover() {
  const former = leader.id;
  const key = 'probe:' + crypto.randomUUID().slice(0, 12);
  const value = crypto.randomUUID();
  notice('Writing a probe through a follower…');
  const written = await action('write', {key, value});
  eventLog('Committed ' + key + ' via ' + name(written.node), 'good');
  await toggle(former, 'stop');
  let next;
  try {
    notice('Stopped ' + name(former) + '. Waiting for a new leader…');
    await until(() => ready && leader.id !== former && stopped?.id === former);
    next = leader.id;
    notice('Checking the committed value through a surviving follower…');
    const read = await action('read', {key});
    if (read.missing || read.value !== value) throw new Error('Probe mismatch after the election.');
    eventLog('Verified ' + key + ' via ' + name(read.node), 'good');
  } finally {
    await toggle(former, 'restart');
  }
  notice('Waiting for ' + name(former) + ' to catch up…');
  const target = leader?.commit_index ?? 0;
  await until(() => stable && nodes.find(n => n.id === former).applied_index >= target);
  const summary = name(next) + ' took over. The value survived and ' + name(former) + ' caught up.';
  notice(summary, 'good');
  eventLog('Failover verified. All three nodes online.', 'good');
}

$('#editor').onsubmit = e => { e.preventDefault(); perform(() => inspect('write')); };
$('#read').onclick = () => perform(() => inspect('read'));
$('#toggle').onclick = () => perform(() => stopped ? toggle(stopped.id, 'restart') : toggle(leader.id, 'stop'));
$('#test').onclick = () => perform(testFailover);
$('#clear').onclick = () => $('#log').replaceChildren();
$('#guide').onclick = () => $('dialog').showModal();
$('#dismiss').onclick = () => $('dialog').close();
refresh();
setInterval(refresh, 850);
