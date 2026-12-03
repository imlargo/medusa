'use strict';

// The page holds no data: it asks the routes next to it, with the token the
// operator typed, kept for this tab only. Everything it shows is set as
// text, never as markup: payloads and errors are whatever a job carried.

const TOKEN_KEY = 'queueadmin.token';
const $ = (id) => document.getElementById(id);

let token = sessionStorage.getItem(TOKEN_KEY) || '';
const cursors = { failed: null, jobs: null };

function notice(text, bad) {
  $('notice').textContent = text;
  $('notice').className = bad ? 'bad' : '';
  $('notice').setAttribute('role', bad ? 'alert' : 'status');
}

async function call(path, method) {
  const response = await fetch(path, {
    method: method || 'GET',
    headers: { Authorization: 'Bearer ' + token },
    cache: 'no-store',
  });
  if (response.status === 401) {
    forget();
    throw new Error('The token is not the right one.');
  }
  if (response.status === 204) {
    return null;
  }
  // Not every answer is this handler's: a proxy in between answers in HTML.
  let body = null;
  try {
    body = await response.json();
  } catch (err) {
    body = null;
  }
  if (!response.ok || body === null) {
    throw new Error((body && body.error) || 'The request failed (' + response.status + ').');
  }
  return body;
}

function cell(text, className) {
  const td = document.createElement('td');
  td.textContent = text;
  if (className) {
    td.className = className;
  }
  return td;
}

function row(cells, className) {
  const tr = document.createElement('tr');
  if (className) {
    tr.className = className;
  }
  tr.append(...cells);
  return tr;
}

function action(label, id, confirmText, run) {
  const td = document.createElement('td');
  td.append(actionButton(label, id, confirmText, run));
  return td;
}

function actionButton(label, id, confirmText, run) {
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = label;
  button.setAttribute('aria-label', label + ' job ' + id);
  button.addEventListener('click', async () => {
    if (!window.confirm(confirmText)) {
      return;
    }
    // Every action of the job, so a second one is not sent while the
    // first is on its way.
    const buttons = button.closest('td').querySelectorAll('button');
    buttons.forEach((each) => { each.disabled = true; });
    try {
      await run();
      await load();
    } catch (err) {
      // The job may have ended in the meantime: show the queue as it is,
      // unless the token was the problem and is gone.
      if (token) {
        await load();
      }
      notice(err.message, true);
    }
  });
  return button;
}

// The steps a job finished. A replica of a version before them sends none.
function stepsOf(job) {
  return job.steps || [];
}

// A failed job that finished steps can go on after them, or do them again.
function retryActions(job) {
  const retry = () => call('jobs/' + job.id + '/retry', 'POST');
  if (stepsOf(job).length === 0) {
    return action('Retry', job.id, 'Put job ' + job.id + ' back in its queue? It runs again from the start.', retry);
  }
  const td = action('Retry', job.id,
    'Put job ' + job.id + ' back in its queue? It goes on after the steps it finished: ' + stepsOf(job).join(', ') + '.', retry);
  td.append(actionButton('Retry from start', job.id,
    'Put job ' + job.id + ' back in its queue and forget the steps it finished? It does all its work again: ' + stepsOf(job).join(', ') + '.',
    () => call('jobs/' + job.id + '/retry?from=start', 'POST')));
  return td;
}

function empty(tbody, columns, text) {
  const td = cell(text, 'empty');
  td.colSpan = columns;
  tbody.append(row([td]));
}

function when(value) {
  return value ? new Date(value).toLocaleString() : '';
}

function seconds(value) {
  if (!value) {
    return '';
  }
  if (value < 90) {
    return Math.round(value) + ' s';
  }
  if (value < 5400) {
    return Math.round(value / 60) + ' min';
  }
  return (value / 3600).toFixed(1) + ' h';
}

function payload(job) {
  return job.payload === undefined ? '' : JSON.stringify(job.payload);
}

function showQueues(queues) {
  const tbody = $('queues');
  tbody.replaceChildren();
  if (queues.length === 0) {
    empty(tbody, 7, 'No unfinished jobs.');
    return;
  }
  for (const queue of queues) {
    tbody.append(row([
      cell(queue.queue), cell('all'),
      cell(queue.ready, 'n'), cell(queue.scheduled, 'n'), cell(queue.running, 'n'), cell(queue.failed, 'n'),
      cell(seconds(queue.oldest_ready_seconds), 'n'),
    ]));
    for (const kind of queue.kinds) {
      tbody.append(row([
        cell(''), cell(kind.kind),
        cell(kind.ready, 'n'), cell(kind.scheduled, 'n'), cell(kind.running, 'n'), cell(kind.failed, 'n'),
        cell(''),
      ], 'sub'));
    }
  }
}

function showFailed(jobs, append) {
  const tbody = $('failed');
  if (!append) {
    tbody.replaceChildren();
  }
  if (jobs.length === 0 && !append) {
    empty(tbody, 9, 'No failed jobs.');
  }
  for (const job of jobs) {
    tbody.append(row([
      cell(job.id, 'n'), cell(job.queue), cell(job.kind), cell(job.attempts, 'n'), cell(when(job.failed_at)),
      cell(job.last_error, 'mono'), cell(stepsOf(job).join(', '), 'mono'), cell(payload(job), 'mono'),
      retryActions(job),
    ]));
  }
}

function showJobs(jobs, append) {
  const tbody = $('jobs');
  if (!append) {
    tbody.replaceChildren();
  }
  if (jobs.length === 0 && !append) {
    empty(tbody, 10, 'No jobs waiting or running.');
  }
  for (const job of jobs) {
    const state = job.cancel_requested ? job.state + ', cancel requested' : job.state;
    tbody.append(row([
      cell(job.id, 'n'), cell(job.queue), cell(job.kind), cell(state),
      cell(job.attempts + ' of ' + job.max_attempts, 'n'), cell(when(job.scheduled_for)),
      cell(job.last_error, 'mono'), cell(stepsOf(job).join(', '), 'mono'), cell(payload(job), 'mono'),
      action('Cancel', job.id, 'Cancel job ' + job.id + '? A job that is running is asked to stop; what it already did stays done.',
        () => call('jobs/' + job.id + '/cancel', 'POST')),
    ]));
  }
}

function showPage(name, show, body, append) {
  cursors[name] = body.next_before;
  show(body.jobs, append);
  $('more-' + name).hidden = !body.next_before;
}

async function older(name, show) {
  showPage(name, show, await call(name + '?before=' + cursors[name]), true);
}

async function load() {
  try {
    // Shown once all three are read, so a failure leaves the page as it was.
    const [queues, failed, jobs] = await Promise.all([call('queues'), call('failed'), call('jobs')]);
    showQueues(queues.queues);
    showPage('failed', showFailed, failed, false);
    showPage('jobs', showJobs, jobs, false);
    signedIn(true);
    notice('Read at ' + new Date().toLocaleTimeString() + '.');
  } catch (err) {
    notice(err.message, true);
  }
}

function signedIn(yes) {
  $('signin').hidden = yes;
  $('content').hidden = !yes;
  $('refresh').hidden = !yes;
  $('signout').hidden = !yes;
}

function forget() {
  token = '';
  sessionStorage.removeItem(TOKEN_KEY);
  signedIn(false);
}

$('signin').addEventListener('submit', (event) => {
  event.preventDefault();
  token = $('token').value.trim();
  $('token').value = '';
  sessionStorage.setItem(TOKEN_KEY, token);
  load();
});
$('refresh').addEventListener('click', load);
$('signout').addEventListener('click', () => {
  forget();
  notice('');
});
$('more-failed').addEventListener('click', () => older('failed', showFailed).catch((err) => notice(err.message, true)));
$('more-jobs').addEventListener('click', () => older('jobs', showJobs).catch((err) => notice(err.message, true)));

if (token) {
  load();
}
