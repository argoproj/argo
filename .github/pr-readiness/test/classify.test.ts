import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import { classifySignals, diagnostics, decide, isExemptAuthor, parseOwners, findPullRequest, pickStepGuidance, targetsDefaultBranch } from '../classify.ts';
import type { CheckRun, Config, SignalState } from '../types.ts';

const config = createRequire(import.meta.url)('../checks.config.json') as Config;

function run(name: string, conclusion: string | null, status = 'completed', app = 'github-actions'): CheckRun {
  return { name, status, conclusion, html_url: `https://example.invalid/${encodeURIComponent(name)}`, app: { slug: app } };
}

// --- classifySignals ---

test('classifySignals maps failing covered checks to failure with guidance', () => {
  const signals = classifySignals([run('Lint', 'failure'), run('Codegen', 'success')], config);
  const lint = signals.find((s) => s.id === 'lint')!;
  assert.equal(lint.state, 'failure');
  assert.ok(lint.guidance.includes('make pre-commit'));
  assert.ok(lint.url!.includes('Lint'));
  assert.equal(signals.find((s) => s.id === 'codegen')!.state, 'success');
});

test('classifySignals ignores unit/e2e and unknown checks entirely', () => {
  const signals = classifySignals(
    [run('Unit Tests', 'failure'), run('Windows Unit Tests', 'failure'), run('E2E Tests (test-api, mysql, true)', 'failure'), run('E2E Tests - Composite result', 'failure'), run('something-new', 'failure')],
    config
  );
  assert.equal(signals.filter((s) => s.state === 'failure').length, 0);
});

test('classifySignals treats absent, skipped and cancelled checks as not-applicable', () => {
  const signals = classifySignals([run('UI build and unit tests', 'skipped'), run('Codegen', 'cancelled')], config);
  assert.equal(signals.find((s) => s.id === 'ui')!.state, 'not-applicable');
  assert.equal(signals.find((s) => s.id === 'codegen')!.state, 'not-applicable');
  assert.equal(signals.find((s) => s.id === 'lint')!.state, 'not-applicable'); // absent
});

test('classifySignals treats in-progress covered checks as pending', () => {
  const signals = classifySignals([run('Lint', null, 'in_progress')], config);
  assert.equal(signals.find((s) => s.id === 'lint')!.state, 'pending');
});

test('classifySignals covers DCO check from the dco app', () => {
  const signals = classifySignals([run('DCO', 'failure', 'completed', 'dco')], config);
  const dco = signals.find((s) => s.id === 'dco')!;
  assert.equal(dco.state, 'failure');
  assert.ok(/sign.?off/i.test(dco.guidance));
});

test('classifySignals treats timed_out and action_required as failure', () => {
  const signals = classifySignals([run('Lint', 'timed_out'), run('Codegen', 'action_required')], config);
  assert.equal(signals.find((s) => s.id === 'lint')!.state, 'failure');
  assert.equal(signals.find((s) => s.id === 'codegen')!.state, 'failure');
});

test('diagnostics reports unmapped failing checks from covered apps for drift detection', () => {
  const { unmapped } = diagnostics([run('Lint Renamed', 'failure'), run('Unit Tests', 'failure')], config);
  assert.deepEqual(unmapped, ['Lint Renamed']);
});

// --- decide ---

const S = (id: string, state: SignalState) => ({ id, state, title: id, guidance: 'g', url: 'u' });

test('decide: failures present -> issues comment, blocking (label applied)', () => {
  const d = decide({
    signals: [S('lint', 'failure'), S('docs', 'pending')],
    templateVerdict: null,
    engaged: false,
    hasContributorReport: false,
  });
  assert.equal(d.variant, 'issues');
  assert.equal(d.shouldComment, true);
  assert.equal(d.blocking, true);
  assert.deepEqual(d.failing, ['lint']);
});

test('decide: a non-compliant template alone is blocking', () => {
  const d = decide({
    signals: [S('lint', 'success')],
    templateVerdict: { compliant: false },
    engaged: false,
    hasContributorReport: false,
  });
  assert.equal(d.variant, 'issues');
  assert.equal(d.blocking, true);
});

test('decide: never post when no failures, not engaged and no contributor report', () => {
  for (const state of ['pending', 'success'] as SignalState[]) {
    const d = decide({
      signals: [S('lint', state)],
      templateVerdict: { compliant: true },
      engaged: false,
      hasContributorReport: false,
    });
    assert.equal(d.shouldComment, false, `state=${state}`);
    assert.equal(d.blocking, false);
  }
});

test('decide: engaged + no failures + pending -> waiting, not blocking (label cleared)', () => {
  const d = decide({
    signals: [S('lint', 'success'), S('docs', 'pending')],
    templateVerdict: null,
    engaged: true,
    hasContributorReport: false,
  });
  assert.equal(d.variant, 'waiting');
  assert.equal(d.shouldComment, true);
  assert.equal(d.blocking, false);
});

test('decide: engaged + all terminal green -> all-clear, not blocking (label cleared)', () => {
  const d = decide({
    signals: [S('lint', 'success'), S('ui', 'not-applicable')],
    templateVerdict: { compliant: true },
    engaged: true,
    hasContributorReport: false,
  });
  assert.equal(d.variant, 'allclear');
  assert.equal(d.shouldComment, true);
  assert.equal(d.blocking, false);
});

test('decide: blocking follows the current verdict, so a failure at a new head re-asserts the label', () => {
  // The bot owns the label outright: blocking mirrors the live check state,
  // with no per-SHA memory. A fresh failing run is blocking again even after
  // an all-clear pass cleared the label.
  const d = decide({
    signals: [S('lint', 'failure')],
    templateVerdict: null,
    engaged: true,
    hasContributorReport: false,
  });
  assert.equal(d.blocking, true);
});

test('decide: a contributor report alone posts a table-only comment (no readiness section, not blocking)', () => {
  for (const state of ['pending', 'success', 'not-applicable'] as SignalState[]) {
    const d = decide({
      signals: [S('lint', state)],
      templateVerdict: { compliant: true },
      engaged: false,
      hasContributorReport: true,
    });
    assert.equal(d.shouldComment, true, `state=${state}`);
    assert.equal(d.variant, null, `state=${state}`);
    assert.equal(d.blocking, false);
  }
});

test('decide: failures still produce the issues variant alongside a contributor report', () => {
  const d = decide({
    signals: [S('lint', 'failure')],
    templateVerdict: null,
    engaged: false,
    hasContributorReport: true,
  });
  assert.equal(d.variant, 'issues');
  assert.equal(d.blocking, true);
});

test('decide: engaged keeps following through to all-clear whether or not a report is available', () => {
  for (const hasContributorReport of [true, false]) {
    const d = decide({ signals: [S('lint', 'success')], templateVerdict: null, engaged: true, hasContributorReport });
    assert.equal(d.variant, 'allclear');
    assert.equal(d.shouldComment, true);
  }
});

// --- author gating ---

const ownersYaml = ['owners:', '- joibel', '', 'approvers:', '- alexec', '', 'reviewers:', '- blkperl', ''].join('\n');

test('parseOwners extracts all three lists', () => {
  assert.deepEqual(parseOwners(ownersYaml), ['joibel', 'alexec', 'blkperl']);
});

test('isExemptAuthor: OWNERS members, bots and Bot-type users are exempt (case-insensitive)', () => {
  assert.equal(isExemptAuthor({ login: 'Joibel', type: 'User' }, ownersYaml), true);
  assert.equal(isExemptAuthor({ login: 'blkperl', type: 'User' }, ownersYaml), true);
  assert.equal(isExemptAuthor({ login: 'dependabot[bot]', type: 'Bot' }, ownersYaml), true);
  assert.equal(isExemptAuthor({ login: 'renovate[bot]', type: 'User' }, ownersYaml), true);
  // the repo's cherry-pick automation must never burn model quota
  assert.equal(isExemptAuthor({ login: 'argo-cd-cherry-pick-bot[bot]', type: 'Bot' }, ownersYaml), true);
  assert.equal(isExemptAuthor({ login: 'github-actions[bot]', type: 'Bot' }, ownersYaml), true);
  assert.equal(isExemptAuthor({ login: 'random-contributor', type: 'User' }, ownersYaml), false);
});

// --- PR resolution ---

test('findPullRequest matches open PR by head sha', () => {
  const prs = [
    { number: 1, head: { sha: 'aaa' } },
    { number: 2, head: { sha: 'bbb' } },
  ];
  assert.equal(findPullRequest(prs, 'bbb')!.number, 2);
  assert.equal(findPullRequest(prs, 'zzz'), null);
});

// --- targetsDefaultBranch: only PRs bound for the default branch, directly or stacked ---

const UPSTREAM = { full_name: 'argoproj/argo-workflows' };
const FORK = { full_name: 'someone/argo-workflows' };
function pr(number: number, baseRef: string, headRef: string, headRepo = UPSTREAM) {
  return { number, base: { ref: baseRef, repo: UPSTREAM }, head: { ref: headRef, repo: headRepo } };
}

test('targetsDefaultBranch accepts a PR targeting the default branch directly', () => {
  const p = pr(1, 'main', 'feature', FORK);
  assert.equal(targetsDefaultBranch(p, [p], 'main'), true);
});

test('targetsDefaultBranch rejects a PR targeting a release branch', () => {
  const p = pr(1, 'release-4.0', 'backport-4.0', FORK);
  assert.equal(targetsDefaultBranch(p, [p], 'main'), false);
});

test('targetsDefaultBranch follows a stack of open PRs up to the default branch', () => {
  const bottom = pr(1, 'main', 'part-1');
  const middle = pr(2, 'part-1', 'part-2');
  const top = pr(3, 'part-2', 'part-3');
  const open = [top, middle, bottom];
  assert.equal(targetsDefaultBranch(top, open, 'main'), true);
  assert.equal(targetsDefaultBranch(middle, open, 'main'), true);
});

test('targetsDefaultBranch rejects a stack that ends on a release branch or a closed PR', () => {
  const bottom = pr(1, 'release-4.0', 'part-1');
  const top = pr(2, 'part-1', 'part-2');
  assert.equal(targetsDefaultBranch(top, [top, bottom], 'main'), false);
  // bottom PR closed/merged: no open PR has head part-1
  assert.equal(targetsDefaultBranch(top, [top], 'main'), false);
});

test('targetsDefaultBranch only follows heads in the base repository', () => {
  // A fork PR whose head branch happens to share the name of the base ref is not part of the stack.
  const forkPr = pr(1, 'main', 'part-1', FORK);
  const top = pr(2, 'part-1', 'part-2');
  assert.equal(targetsDefaultBranch(top, [top, forkPr], 'main'), false);
});

test('targetsDefaultBranch terminates on a cycle', () => {
  const a = pr(1, 'b', 'a');
  const b = pr(2, 'a', 'b');
  assert.equal(targetsDefaultBranch(a, [a, b], 'main'), false);
});

// --- pickStepGuidance: choose per-step guidance for the features check ---

const featureSignal = {
  guidance: 'generic feature guidance',
  stepGuidance: {
    'No ./.features/*.md addition or update': 'run make feature-new',
    'Validate ./.features/*.md changes': 'run make features-validate',
  },
};

test('pickStepGuidance returns the failing step guidance', () => {
  const steps = [
    { name: 'Check if feature PR', conclusion: 'success' },
    { name: 'No ./.features/*.md addition or update', conclusion: 'failure' },
  ];
  assert.equal(pickStepGuidance(featureSignal, steps), 'run make feature-new');
});

test('pickStepGuidance falls back to generic guidance when no mapped step failed', () => {
  assert.equal(pickStepGuidance(featureSignal, [{ name: 'something else', conclusion: 'failure' }]), 'generic feature guidance');
  assert.equal(pickStepGuidance(featureSignal, null), 'generic feature guidance');
  assert.equal(pickStepGuidance({ guidance: 'g', stepGuidance: null }, []), 'g');
});
