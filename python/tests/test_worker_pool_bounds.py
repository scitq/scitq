"""worker_pool cpu/mem/disk/gpumem bounds: operator + arithmetic expression.

Regression for workflow 5646: `disk: ">= max(400, {SAMPLE_COUNT} * 0.25 * 1.1)"`
reached the recruiter with no disk term at all, and `">= {SAMPLE_COUNT} * 0.3"`
became `disk>=<SAMPLE_COUNT>` (only the leading integer was read)."""
from types import SimpleNamespace

import pytest

from scitq2.recruit import FieldExpr
from scitq2.yaml_runner import _build_worker_pool

PARAMS = SimpleNamespace(depth="2M", disk_gb="700")
VARS = {"SAMPLE_COUNT": "1651"}


def _match(wp_def):
    return _build_worker_pool(wp_def, PARAMS, extra_vars=VARS).match


@pytest.mark.parametrize("disk, expected", [
    (">= 1200", FieldExpr("disk", ">=", 1200)),
    (1200, FieldExpr("disk", ">=", 1200)),
    ("1200", FieldExpr("disk", ">=", 1200)),
    (">= {params.disk_gb}", FieldExpr("disk", ">=", 700)),
    (">= {SAMPLE_COUNT} * 0.3", FieldExpr("disk", ">=", 496)),   # 495.3 rounded up
    (">= max(400, {SAMPLE_COUNT} * 0.25 * 1.1)", FieldExpr("disk", ">=", 455)),  # 454.025 up
    ("<= {SAMPLE_COUNT} * 0.3", FieldExpr("disk", "<=", 495)),   # rounded down
    ("max(400, {SAMPLE_COUNT} * 0.3)", FieldExpr("disk", ">=", 496)),
])
def test_disk_bound(disk, expected):
    assert _match({"disk": disk}) == {expected}


def test_disk_cond_with_expression_branch():
    wp = {"disk": {
        "cond": "{params.depth}",
        "1x5,10,15,20M": ">= max(400, {SAMPLE_COUNT} * 0.3 * 1.1)",
        "default": ">= max(400, {SAMPLE_COUNT} * 0.25 * 1.1)",
    }}
    assert _match(wp) == {FieldExpr("disk", ">=", 455)}


@pytest.mark.parametrize("disk", [">= lots", ">= {UNKNOWN} * 2", "== 2.5"])
def test_unevaluable_bound_raises(disk):
    with pytest.raises(ValueError, match="worker_pool.disk"):
        _match({"disk": disk})
