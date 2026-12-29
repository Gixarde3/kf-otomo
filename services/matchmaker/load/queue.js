// The matchmaker load test (03-matchmaker §12 step 7): many clients queue one lane through the Gateway at once,
// and every one of them must be placed. Each virtual user is one player leading a party of one in
// the duo pool: it creates its party, queues, and reads its state until it is in a match. The wait
// from queuing to the read that first shows the match is the queue_wait trend; its p95 is the
// number the test records. smoke/stack.sh runs it after the stack is up, with tokens it minted:
//
//   k6 run -e GATEWAY=http://127.0.0.1:18500 -e TOKENS=/tmp/tokens.json -e CLIENTS=500 \
//     -e SUMMARY=/tmp/queue-summary.txt services/matchmaker/load/queue.js
//
// TOKENS is a JSON array of player tokens, one per client. Zero double matches is not measured
// here: the stack test checks it in the databases afterwards, where the rows are the truth.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';

const GATEWAY = __ENV.GATEWAY || 'http://127.0.0.1:18500';
const CLIENTS = parseInt(__ENV.CLIENTS || '100', 10);
const TOKENS = JSON.parse(open(__ENV.TOKENS));
const POLL = parseFloat(__ENV.POLL || '0.5');
const DEADLINE = parseFloat(__ENV.DEADLINE || '120');

const queueWait = new Trend('queue_wait', true);
const matched = new Counter('matched');
const unmatched = new Counter('unmatched');

export const options = {
  scenarios: {
    queue: {
      executor: 'per-vu-iterations',
      vus: CLIENTS,
      iterations: 1,
      maxDuration: `${DEADLINE + 60}s`,
    },
  },
  thresholds: {
    // Every client is placed: a pool of two and an even number of parties leaves nobody out.
    matched: [`count==${CLIENTS}`],
    unmatched: ['count==0'],
    checks: ['rate==1'],
  },
};

function headers(token) {
  return { headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' } };
}

export default function () {
  const token = TOKENS[__VU - 1];
  const h = headers(token);

  check(http.post(`${GATEWAY}/api/player/session/me/init`, null, h), { 'profile 200': (r) => r.status === 200 });
  const party = http.post(`${GATEWAY}/api/player/session/party`, null, h);
  if (!check(party, { 'party 201': (r) => r.status === 201 })) {
    unmatched.add(1);
    return;
  }
  const partyID = party.json('party_id');
  const url = `${GATEWAY}/api/player/match?party_id=${partyID}`;

  const queued = http.post(url, JSON.stringify({ pool_id: 'duo', settings: {} }), h);
  if (!check(queued, { 'queue 201': (r) => r.status === 201 })) {
    unmatched.add(1);
    return;
  }
  const start = Date.now();

  while ((Date.now() - start) / 1000 < DEADLINE) {
    sleep(POLL);
    const read = http.get(url, h);
    if (read.status !== 200) {
      continue;
    }
    if (read.json('state') === 'in_match') {
      queueWait.add(Date.now() - start);
      matched.add(1);
      return;
    }
  }
  unmatched.add(1);
}

export function handleSummary(data) {
  const wait = data.metrics.queue_wait ? data.metrics.queue_wait.values : {};
  const count = (name) => (data.metrics[name] ? data.metrics[name].values.count : 0);
  const ms = (v) => (v === undefined ? 'n/a' : `${Math.round(v)} ms`);
  const lines = [
    `clients            ${CLIENTS}`,
    `matched            ${count('matched')}`,
    `unmatched          ${count('unmatched')}`,
    `queue wait p50     ${ms(wait.med)}`,
    `queue wait p95     ${ms(wait['p(95)'])}`,
    `queue wait max     ${ms(wait.max)}`,
    `http requests      ${count('http_reqs')}`,
    '',
  ].join('\n');
  const out = { stdout: lines };
  if (__ENV.SUMMARY) {
    out[__ENV.SUMMARY] = lines;
  }
  return out;
}
