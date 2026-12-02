"""Tests for `{unique_suffix}` — opt-in collision-avoidance placeholder
in publish paths.

Semantics (spec: docs/usage/yaml-templates.md):

  * Resolved ONCE at workflow.compile() time.
  * NEW workflow: the server picks the first free suffix ("" then
    "-N") and reserves its folders (ReservePublishSuffix; the selection
    rules are tested server-side).
  * EXTEND workflow: derive from any existing task's publish URI
    by prefix-matching the template — no filesystem listing, no
    accidental new folder.
  * Zero cost when no publish template uses the placeholder.

These tests target the substitution + derivation logic directly so
we don't need a live server; the new-workflow case checks what the
client asks the server for.
"""
from types import SimpleNamespace

import pytest

from scitq2.workflow import Output, Task, Step, Workflow, _ExtendContext


class _FakeClient:
    """Stand-in for Scitq2Client: records reserve_publish_suffix calls
    and answers with a fixed suffix."""

    def __init__(self, suffix=''):
        self._suffix = suffix
        self.reserve_calls = []

    def reserve_publish_suffix(self, workflow_id, prefixes):
        self.reserve_calls.append((workflow_id, prefixes))
        return self._suffix


def _make_workflow(publish_template, workflow_id=42, workflow_name='wf',
                   workspace_root='azure://ws', extend=None):
    """Assemble a minimal Workflow with one Step and one Task whose
    publish template contains `{unique_suffix}`. Bypasses the DSL's
    server round-trips so the resolver can be exercised in isolation.
    """
    wf = Workflow.__new__(Workflow)  # skip __init__ (needs kwargs we don't care about)
    wf._steps = {}
    wf.workflow_id = workflow_id
    wf.name = workflow_name
    wf.full_name = workflow_name
    wf.workspace_root = workspace_root
    wf.publish_suffix = None
    wf._extend = extend
    step = Step.__new__(Step)
    step.name = 's'
    step.tasks = []
    step.workflow = wf
    step.step_id = 1
    step.outputs_globs = {}
    # Bypass Task.__init__ — it dereferences step.naming_strategy and
    # other attributes we don't need for the resolver. The resolver
    # only reads task.publish.
    task = Task.__new__(Task)
    task.publish = publish_template
    task.step = step
    task.full_name = 't'
    step.tasks.append(task)
    wf._steps['s'] = step
    return wf


# ---------------- new workflow: listing-based resolution ----------------


def test_no_placeholder_no_resolution():
    """Zero cost when no publish template uses the placeholder —
    resolver returns immediately, publish_suffix stays None."""
    wf = _make_workflow('s3://bkt/fixed/{SAMPLE}/')  # no {unique_suffix}
    client = _FakeClient()
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix is None
    assert client.reserve_calls == []


def test_new_workflow_reserves_through_server():
    """The server's answer becomes the suffix; the client sends the
    publish path up to the placeholder, with its workflow id."""
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/')
    client = _FakeClient('-2')
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == '-2'
    assert client.reserve_calls == [(42, ['s3://bkt/x'])]


def test_workflow_scope_substitutions_in_prefix():
    """{workflow_name} in the prefix is substituted before the
    reservation — otherwise the server would reserve a URI containing
    the literal placeholder."""
    wf = _make_workflow(
        's3://bkt/{workflow_name}{unique_suffix}/{PAIR.REF}/',
        workflow_name='binning',
    )
    client = _FakeClient()
    wf._resolve_publish_suffix(client)
    assert client.reserve_calls == [(42, ['s3://bkt/binning'])]


def test_task_compile_substitutes_resolved_suffix():
    """After resolution, Task.compile's publish substitution swaps
    `{unique_suffix}` with the resolved value across every task."""
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/')
    wf.publish_suffix = '-2'
    task = wf._steps['s'].tasks[0]
    # Simulate the substitution block Task.compile runs.
    resolved = task.publish
    resolved = resolved.replace('{workflow_id}', str(wf.workflow_id))
    resolved = resolved.replace('{workflow_name}', wf.name)
    resolved = resolved.replace('{unique_suffix}', wf.publish_suffix or '')
    assert resolved == 's3://bkt/x-2/{PAIR.REF}/'


def test_downstream_input_reads_the_resolved_publish_path():
    """A downstream task reading an upstream output that is published
    must get the same path the upstream task publishes to — placeholders
    substituted (workflow 5771: the compile got `jaguar{unique_suffix}/`
    literally and downloaded nothing)."""
    wf = _make_workflow('s3://bkt/{workflow_name}/jaguar{unique_suffix}/{workflow_id}/S1/')
    wf.publish_suffix = '-1'
    task = wf._steps['s'].tasks[0]
    expected = 's3://bkt/wf/jaguar-1/42/S1/'
    assert task.resolved_publish() == expected
    assert Output(task).resolve_path() == expected
    assert Output(task, grouped=True).resolve_path() == [expected]


# ---------------- extend: derivation from existing tasks ----------------


def _make_extend_context(step_name, existing_publish):
    """Build a minimal _ExtendContext with one existing task whose
    resolved publish URI we want the resolver to parse."""
    step_ids = {step_name: 1}
    tasks_by_step = {1: {'task_1': (100, 'cmd', 'ctnr', 'S', existing_publish)}}
    return _ExtendContext(
        workflow_id=42,
        retry_failed_only=False,
        step_ids=step_ids,
        tasks_by_step=tasks_by_step,
        workflow_name='wf',
    )


def test_extend_derives_empty_suffix_from_clean_publish():
    ext = _make_extend_context('s', 's3://bkt/x/S001/')
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/', extend=ext)
    client = _FakeClient('-9')
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == ''
    assert client.reserve_calls == [], "extend keeps the original folder"


def test_extend_derives_minus_one_from_suffixed_publish():
    ext = _make_extend_context('s', 's3://bkt/x-1/S001/')
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/', extend=ext)
    client = _FakeClient('-9')
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == '-1'
    assert client.reserve_calls == []


def test_extend_derives_workflow_name_prefix():
    """Prefix with {workflow_name} — the derivation must substitute
    workflow_name in the template prefix before matching the existing
    URI."""
    ext = _make_extend_context('s', 's3://bkt/binning-1/S001/')
    wf = _make_workflow(
        's3://bkt/{workflow_name}{unique_suffix}/{PAIR.REF}/',
        workflow_name='binning',
        extend=ext,
    )
    client = _FakeClient()
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == '-1'


def test_extend_falls_through_to_new_when_existing_task_missing():
    """Extend context is present but has NO tasks for the step that
    uses the placeholder → derivation returns None → resolver falls
    through to the fresh listing path (documented behaviour)."""
    # An extend context whose tasks_by_step doesn't include our step.
    ext = _ExtendContext(
        workflow_id=42, retry_failed_only=False,
        step_ids={'s': 1}, tasks_by_step={}, workflow_name='wf',
    )
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/', extend=ext)
    client = _FakeClient('-1')
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == '-1'
    assert client.reserve_calls == [(42, ['s3://bkt/x'])], \
        "expected fallback to a new reservation when derivation fails"


def test_new_workflow_when_extend_has_no_matching_publish():
    """Extend context has tasks, but their existing publish URI
    doesn't start with our template's prefix — derivation returns
    None, resolver falls through to fresh listing."""
    ext = _make_extend_context('s', 's3://other/bucket/S001/')
    wf = _make_workflow('s3://bkt/x{unique_suffix}/{PAIR.REF}/', extend=ext)
    client = _FakeClient('-1')
    wf._resolve_publish_suffix(client)
    assert wf.publish_suffix == '-1'
    assert client.reserve_calls == [(42, ['s3://bkt/x'])]
