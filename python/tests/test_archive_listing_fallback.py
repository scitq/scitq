"""ENA/SRA sample listing falls back to the other archive when the named
one fails; `source: ena@strict` / `sra@strict` keeps to the named one.
Both listings must yield the same samples and the same run+fastq:// URIs."""
import json
import urllib.error
from types import SimpleNamespace

import pytest

from scitq2 import biology, yaml_runner

# One project, two samples (the second with two runs), as each archive
# describes it. Values follow the real PRJNA1023797 records.
ENA_JSON = [
    {"run_accession": "SRR1", "sample_accession": "SAMN1", "secondary_sample_accession": "SRS1",
     "sample_alias": "LUM3_250", "study_accession": "PRJNA1", "library_layout": "SINGLE",
     "library_strategy": "WGS", "read_count": "100", "base_count": "1000", "nominal_length": "",
     "first_public": "2024-06-30", "last_updated": "2024-06-30"},
    {"run_accession": "SRR2", "sample_accession": "SAMN2", "secondary_sample_accession": "SRS2",
     "sample_alias": "IMM_017", "study_accession": "PRJNA1", "library_layout": "SINGLE",
     "library_strategy": "WGS", "read_count": "200", "base_count": "2000", "nominal_length": "",
     "first_public": "2024-06-30", "last_updated": "2024-06-30"},
    {"run_accession": "SRR3", "sample_accession": "SAMN2", "secondary_sample_accession": "SRS2",
     "sample_alias": "IMM_017", "study_accession": "PRJNA1", "library_layout": "SINGLE",
     "library_strategy": "AMPLICON", "read_count": "300", "base_count": "3000", "nominal_length": "",
     "first_public": "2024-06-30", "last_updated": "2024-06-30"},
]


def _sra_row(run, biosample, srs, alias, strategy, spots, bases, study="PRJNA1"):
    fields = {
        "Run": run, "ReleaseDate": "2024-06-30 04:48:27", "LoadDate": "2024-06-30 02:51:09",
        "spots": spots, "bases": bases, "avgLength": "149", "size_MB": "2047",
        "Experiment": "SRX" + run[3:], "LibraryName": alias, "LibraryStrategy": strategy,
        "LibrarySelection": "RANDOM", "LibrarySource": "METAGENOMIC", "LibraryLayout": "SINGLE",
        "InsertSize": "0", "Platform": "ION_TORRENT", "Model": "Ion Torrent S5 XL",
        "SRAStudy": "SRP1", "BioProject": study, "Sample": srs, "BioSample": biosample,
        "TaxID": "646099", "ScientificName": "human metagenome", "SampleName": alias,
        "Submission": "SRA1",
    }
    return "<Row>" + "".join(f"<{k}>{v}</{k}>" for k, v in fields.items()) + "</Row>"


SRA_ROWS = [
    _sra_row("SRR1", "SAMN1", "SRS1", "LUM3_250", "WGS", "100", "1000"),
    _sra_row("SRR2", "SAMN2", "SRS2", "IMM_017", "WGS", "200", "2000"),
    _sra_row("SRR3", "SAMN2", "SRS2", "IMM_017", "AMPLICON", "300", "3000"),
    # A full-text hit from another project: dropped by the identifier check.
    _sra_row("SRR9", "SAMN9", "SRS9", "OTHER", "WGS", "900", "9000", study="PRJNA9"),
]


class Archives:
    """Fake HTTP for both archives. `ena` / `sra` is 'ok', 'empty' or 'down'."""

    def __init__(self, ena="ok", sra="ok"):
        self.ena, self.sra = ena, sra
        self.calls = []

    def __call__(self, url):
        self.calls.append(url)
        state = self.ena if "ebi.ac.uk" in url else self.sra
        if state == "down":
            raise urllib.error.URLError("connection refused")
        if "ebi.ac.uk" in url:
            return json.dumps(ENA_JSON if state == "ok" else []).encode()
        if "esearch" in url:
            n = len(SRA_ROWS) if state == "ok" else 0
            return (f"<eSearchResult><Count>{n}</Count><QueryKey>1</QueryKey>"
                    f"<WebEnv>W</WebEnv></eSearchResult>").encode()
        return f"<SraRunInfo>{''.join(SRA_ROWS)}</SraRunInfo>".encode()

    def hit(self, host):
        return any(host in c for c in self.calls)


@pytest.fixture
def archives(monkeypatch):
    def install(**states):
        fake = Archives(**states)
        monkeypatch.setattr(biology, "_http_get", fake)
        monkeypatch.setattr(biology, "RETRY_DELAY", 0)
        return fake
    return install


def iterate(source, **extra):
    iter_def = {"name": "sample", "source": source, "identifier": "PRJNA1",
                "group_by": "sample_accession", **extra}
    items, _ = yaml_runner._build_single_iterator(iter_def, SimpleNamespace())
    return {i["SAMPLE"]: i["_sample"] for i in items}


def summary(samples):
    return {tag: (s.fastqs, s.sample_alias, s.secondary_sample_accession) for tag, s in samples.items()}


EXPECTED = {
    "SAMN1": (["run+fastq://SRR1"], "LUM3_250", "SRS1"),
    "SAMN2": (["run+fastq://SRR2", "run+fastq://SRR3"], "IMM_017", "SRS2"),
}


def test_ena_and_sra_listings_give_the_same_samples(archives):
    archives()
    ena = summary(iterate("ena"))
    sra = summary(iterate("sra"))
    assert {k: (sorted(v[0]), *v[1:]) for k, v in ena.items()} == EXPECTED
    # SRA keeps its own transport (sra-aws), the samples are the same.
    assert {k: (sorted(u.replace("@sra-aws", "") for u in v[0]), *v[1:]) for k, v in sra.items()} == EXPECTED


@pytest.mark.parametrize("ena_state", ["down", "empty"])
def test_ena_falls_back_to_sra(archives, ena_state):
    fake = archives(ena=ena_state)
    got = summary(iterate("ena"))
    assert {k: (sorted(v[0]), *v[1:]) for k, v in got.items()} == EXPECTED
    assert fake.hit("eutils")


def test_ena_strict_keeps_to_ena(archives):
    fake = archives(ena="down")
    with pytest.raises(urllib.error.URLError):
        iterate("ena@strict")
    assert not fake.hit("eutils")
    # Two attempts: the call and its retry.
    assert sum("ebi.ac.uk" in c for c in fake.calls) == 2


def test_ena_strict_empty_lists_nothing(archives):
    fake = archives(ena="empty")
    assert iterate("ena@strict") == {}
    assert not fake.hit("eutils")


def test_sra_falls_back_to_ena(archives):
    fake = archives(sra="down")
    assert set(iterate("sra")) == {"SAMN1", "SAMN2"}
    assert fake.hit("ebi.ac.uk")


def test_both_archives_down_raises(archives):
    archives(ena="down", sra="down")
    with pytest.raises(urllib.error.URLError):
        iterate("ena")


@pytest.mark.parametrize("ena_state", ["ok", "down"])
def test_where_applies_to_either_listing(archives, ena_state):
    archives(ena=ena_state)
    samples = iterate("ena", where={"library_strategy": "WGS"})
    assert {k: s.fastqs for k, s in samples.items()} == {
        "SAMN1": ["run+fastq://SRR1"], "SAMN2": ["run+fastq://SRR2"]}


def test_sra_source_applies_where(archives):
    archives()
    samples = iterate("sra", where={"library_strategy": "AMPLICON"})
    assert list(samples) == ["SAMN2"]


def test_strict_is_only_for_archive_sources():
    with pytest.raises(ValueError, match="@strict"):
        yaml_runner._split_source("uri@strict")
    with pytest.raises(ValueError, match="@strict"):
        yaml_runner._split_source("ena@lenient")
    assert yaml_runner._split_source("sra@strict") == ("sra", True)
    assert yaml_runner._split_source("ena") == ("ena", False)
