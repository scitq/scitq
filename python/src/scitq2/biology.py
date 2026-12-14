import json
import time
import urllib.error
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
from typing import Any, Dict, Iterator, List, Optional, Iterable, Literal
import re
from .uri import URI, URIObject
import sys


# Only fields that exist in ENA (and possibly SRA after remapping)
ALLOWED_FIELDS = {
    "run_accession", "first_public", "last_updated", 
    "experiment_accession", "library_name", "library_strategy", "library_selection",
    "library_source", "library_layout", "instrument_platform", "instrument_model",
    "study_accession", "sample_accession", "scientific_name", "sample_alias", "secondary_sample_accession",
    "insert_size", "tax_id", "read_count", "base_count", "nominal_length", "fastq_bytes"
}

NUMERIC_FIELDS = {
    "insert_size", "tax_id", "read_count", "base_count", "nominal_length", "fastq_bytes" 
}

SINGLE="SINGLE"
PAIRED="PAIRED"
UNKNOWN="UNKNOWN"
AUTO="AUTO"


def try_float(s):
    try:
        return float(s)
    except:
        return 0.0

class FieldExpr:
    """A object representing a Sample filtering condition. This should not be used directly, use SampleFilter together with an S expression
    
    Example:
    expr = S.library_strategy == "WGS"
    """


    def __init__(self, field: str, op: str, value: Any):
        self.field = field
        self.op = op
        self.value = value

    def matches(self, record: Dict[str, Any]) -> bool:
        val = record[self.field]
        if self.op == "==":
            return val == self.value
        elif self.op == "in":
            return val in self.value
        elif self.op == ">":
            return val > self.value
        elif self.op == ">=":
            return val >= self.value
        elif self.op == "<":
            return val < self.value
        elif self.op == "<=":
            return val <= self.value
        else:
            raise ValueError(f"Unsupported operator: {self.op}")

    def __repr__(self):
        return f"{self.field} {self.op} {self.value}"


class FieldBuilder:
    def __init__(self, field: str):
        self.field = field

    def __eq__(self, value): return FieldExpr(self.field, "==", value)
    def isin(self, values): return FieldExpr(self.field, "in", values)

    def __check_numeric(self):
        if self.field not in NUMERIC_FIELDS:
            raise TypeError(f"Field '{self.field}' does not support numeric comparisons")

    def __ge__(self, value): self.__check_numeric(); return FieldExpr(self.field, ">=", value)
    def __gt__(self, value): self.__check_numeric(); return FieldExpr(self.field, ">", value)
    def __le__(self, value): self.__check_numeric(); return FieldExpr(self.field, "<=", value)
    def __lt__(self, value): self.__check_numeric(); return FieldExpr(self.field, "<", value)


# Static filter interface (S.<field_name>) — EBI field names only
class S:
    """
    Static filter interface for ENA/SRA fields.
    This class provides a set of fields that can be used to filter samples
    based on their attributes such as run_accession, first_public, last_updated,
    read_count, base_count, average_read_length, size_mb, experiment_accession,
    library_name, library_strategy, library_selection, library_source, library_layout,
    insert_size, instrument_platform, instrument_model, study_accession,
    sample_accession, tax_id, scientific_name, sample_alias, and secondary_sample_accession.
    Usage:
    sample_filter = SampleFilter(
        S.library_strategy == "WGS",
        S.read_count >= 1000000,
        S.first_public >= "2020-01-01"
    )
    """
    run_accession = FieldBuilder("run_accession")
    first_public = FieldBuilder("first_public")
    last_updated = FieldBuilder("last_updated")
    read_count = FieldBuilder("read_count")
    base_count = FieldBuilder("base_count")
    average_read_length = FieldBuilder("average_read_length")
    size_mb = FieldBuilder("size_mb")
    experiment_accession = FieldBuilder("experiment_accession")
    library_name = FieldBuilder("library_name")
    library_strategy = FieldBuilder("library_strategy")
    library_selection = FieldBuilder("library_selection")
    library_source = FieldBuilder("library_source")
    library_layout = FieldBuilder("library_layout")
    insert_size = FieldBuilder("insert_size")
    instrument_platform = FieldBuilder("instrument_platform")
    instrument_model = FieldBuilder("instrument_model")
    study_accession = FieldBuilder("study_accession")
    sample_accession = FieldBuilder("sample_accession")
    tax_id = FieldBuilder("tax_id")
    scientific_name = FieldBuilder("scientific_name")
    sample_alias = FieldBuilder("sample_alias")
    secondary_sample_accession = FieldBuilder("secondary_sample_accession")


class SampleFilter:
    """A SampleFilter object to filter Samples based on FieldExpr expressions.
    Usage:
    filter = SampleFilter(
        S.library_strategy == "WGS",
        S.read_count >= 1000000
    )
    samples = ENA(
        identifier="PRJNA123456",
        group_by="sample_accession",
        filter=filter
    )

    SampleFilter can use the following atributes from S:
    - run_accession
    - first_public
    - last_updated
    - experiment_accession
    - library_name
    - library_strategy
    - library_selection
    - library_source
    - library_layout
    - instrument_platform
    - instrument_model
    - study_accession
    - sample_accession
    - scientific_name
    - sample_alias
    - secondary_sample_accession
    - insert_size
    - tax_id
    - read_count
    - base_count
    - nominal_length
    - fastq_bytes
    """

    def __init__(self, *expressions: FieldExpr):
        self.expressions = expressions

    def matches(self, record: Dict[str, Any]) -> bool:
        return all(expr.matches(record) for expr in self.expressions)


def _filter_fields(record: Dict[str, Any]) -> Dict[str, Any]:
    return {k: tuple(map(int,v.split(';'))) if k=='fastq_bytes' and type(v)==str else 
                (int(v) if k in NUMERIC_FIELDS else
                    v
                )
            for k, v in record.items() if k in ALLOWED_FIELDS and v!=''}


# Sentinel value for inconsistent fields
Undefined = object()

def with_properties(cls):
    for field in ALLOWED_FIELDS:
        singular = field
        plural = field + "s"

        def make_singular(name=singular):
            return property(lambda self: self._get_singular(name), doc=f"Singular value of '{name}' or Undefined.")

        def make_plural(name=singular):
            return property(lambda self: self._get_plural(name), doc=f"All values of '{name}' as a list.")

        setattr(cls, singular, make_singular())
        setattr(cls, plural, make_plural())

    return cls


@with_properties
class Sample:
    def __init__(self, tag: str, records: List[Dict[str, Any]], download_method: str = '', from_uri: bool = False, layout: str=AUTO):
        """
        A group of FASTQs representing a sample.
        """
        self.tag = tag
        self._records = records
        if download_method:
            self._uri_option = '@' + download_method
        else:
            self._uri_option = ''
        self._from_uri = from_uri
        self._layout = layout
        self._compute_fields()


    def _compute_fields(self):
        self._fields = {}
        for key in ALLOWED_FIELDS:
            values = {r[key] for r in self._records if key in r}
            values.discard(None)
            self._fields[key] = list(values)

        # Prefer directly provided FASTQ URIs if present (URI-based discovery),
        # otherwise fall back to building from run_accession (ENA/SRA sources).
        if self._from_uri:
            uris: List[str] = []
            for r in self._records:
                uris.extend(r['fastqs'])
            self.fastqs = uris
        else:
            if self._layout == SINGLE and self.library_layout == PAIRED:
                self._uri_option += '@only-read1'
            if self._layout == PAIRED and self.library_layout == SINGLE:
                self.fastqs = []
            else:
                self.fastqs = [
                    f"run+fastq{self._uri_option}://{r['run_accession']}" if isinstance(r, dict) else f"run+fastq{self._uri_option}://{getattr(r, 'run_accession')}"
                    for r in self._records
                    if (isinstance(r, dict) and ('run_accession' in r)) or (not isinstance(r, dict) and hasattr(r, 'run_accession'))
                ]
            
    def __repr__(self):
        return f"<Sample {self.tag}>"

    def _get_singular(self, name: str):
        values = self._fields.get(name, [])
        if len(values) == 1:
            return values[0]
        return Undefined

    def _get_plural(self, name: str):
        return self._fields.get(name, [])

    def is_empty(self):
        return len(self.fastqs)==0

def _group_samples(data: List[Dict[str, Any]], group_by: str, download_method: str = '', layout: str=AUTO) -> List[Sample]:
    groups: Dict[str, List[Dict[str, Any]]] = {}
    for record in data:
        tag = record[group_by]
        if tag:
            groups.setdefault(tag, []).append(record)
    samples: List[Sample] = []
    for tag, records in groups.items():
        sample = Sample(tag, records, download_method, layout=layout)
        if not sample.is_empty():
            samples.append(sample)
    return samples

ENA_FIELDS = (
    "run_accession,first_public,last_updated,read_count,base_count,nominal_length,"
    "fastq_bytes,experiment_accession,library_name,library_strategy,library_selection,"
    "library_source,library_layout,instrument_platform,instrument_model,"
    "study_accession,sample_accession,tax_id,scientific_name,sample_alias,secondary_sample_accession"
)
EUTILS = "https://eutils.ncbi.nlm.nih.gov/entrez/eutils"
HTTP_TIMEOUT = 120
RETRY_DELAY = 5
SRA_PAGE = 5000


def _http_get(url: str) -> bytes:
    with urllib.request.urlopen(url, timeout=HTTP_TIMEOUT) as response:
        return response.read()


def _ena_records(identifier: str) -> List[Dict[str, Any]]:
    """Runs of `identifier` from the ENA portal, with ENA field names."""
    url = (
        "https://www.ebi.ac.uk/ena/portal/api/filereport"
        f"?accession={urllib.parse.quote(identifier)}&result=read_run&format=json&fields={ENA_FIELDS}"
    )
    try:
        body = _http_get(url)
    except urllib.error.HTTPError as e:
        if e.code == 404:
            raise ValueError(f"Identifier '{identifier}' not found in ENA")
        detail = e.read().decode("utf-8", errors="replace").strip()
        raise RuntimeError(f"ENA request {url} failed with status {e.code}: {e.reason} {detail}") from e
    return json.loads(body) if body.strip() else []


def _sra_records(identifier: str) -> List[Dict[str, Any]]:
    """Runs of `identifier` from NCBI SRA (E-utilities runinfo), mapped to
    ENA field names so that both listings yield the same samples."""
    q = urllib.parse.quote(identifier)
    search = ET.fromstring(_http_get(f"{EUTILS}/esearch.fcgi?db=sra&term={q}&usehistory=y&retmax=0&tool=scitq"))
    count = int(search.findtext("Count") or 0)
    webenv, query_key = search.findtext("WebEnv"), search.findtext("QueryKey")
    rows: List[Dict[str, str]] = []
    for start in range(0, count, SRA_PAGE):
        page = ET.fromstring(_http_get(
            f"{EUTILS}/efetch.fcgi?db=sra&query_key={query_key}&WebEnv={webenv}"
            f"&rettype=runinfo&retstart={start}&retmax={SRA_PAGE}&tool=scitq"))
        rows.extend({c.tag: (c.text or "") for c in row} for row in page.iter("Row"))
    if len(rows) != count:
        raise RuntimeError(f"SRA listing of '{identifier}' returned {len(rows)} runs, expected {count}")

    # esearch is a full-text search: keep only runs the identifier designates.
    wanted = {i.strip() for i in identifier.split(",")}
    keys = ("Run", "Experiment", "Sample", "BioSample", "SRAStudy", "BioProject", "Submission", "TaxID")
    return [{
        "run_accession": r["Run"],
        "experiment_accession": r["Experiment"],
        "sample_accession": r["BioSample"],
        "secondary_sample_accession": r["Sample"],
        "study_accession": r["BioProject"],
        "library_name": r["LibraryName"],
        "library_strategy": r["LibraryStrategy"],
        "library_source": r["LibrarySource"],
        "library_selection": r["LibrarySelection"],
        "library_layout": r["LibraryLayout"],
        "nominal_length": "" if r.get("InsertSize", "0") == "0" else r["InsertSize"],
        "instrument_platform": r["Platform"],
        "instrument_model": r["Model"],
        "scientific_name": r["ScientificName"],
        "tax_id": r["TaxID"],
        "sample_alias": r["SampleName"],
        "base_count": r["bases"],
        "read_count": r["spots"],
        "fastq_bytes": int(try_float(r.get("size_MB", "")) * 1_000_000),
        "first_public": r["ReleaseDate"][:10],
        "last_updated": r["LoadDate"][:10],
    } for r in rows if wanted & {r.get(k) for k in keys}]


_LISTINGS = {"ena": _ena_records, "sra": _sra_records}


def _fetch(source: str, identifier: str) -> List[Dict[str, Any]]:
    """One listing call, retried once on error."""
    try:
        return _LISTINGS[source](identifier)
    except Exception as e:
        print(f"⚠️ {source.upper()} listing of {identifier} failed, retrying: {e}", file=sys.stderr)
        time.sleep(RETRY_DELAY)
        return _LISTINGS[source](identifier)


def _list_runs(identifier: str, primary: str, strict: bool) -> List[Dict[str, Any]]:
    """Run records for `identifier`: from `primary`, falling back to the
    other archive (ENA <-> SRA) when `primary` errors or lists no run.
    `strict` keeps to `primary`. A listing that ends empty while one
    archive errored raises that error."""
    order = [primary] if strict else [primary, "sra" if primary == "ena" else "ena"]
    error: Optional[Exception] = None
    for source in order:
        try:
            records = _fetch(source, identifier)
        except Exception as e:
            print(f"⚠️ {source.upper()} listing of {identifier} failed: {e}", file=sys.stderr)
            error = e
            continue
        if records:
            if source != primary:
                print(f"⚠️ {identifier}: runs listed from {source.upper()} instead of {primary.upper()}", file=sys.stderr)
            return records
        print(f"⚠️ {source.upper()} lists no run for {identifier}", file=sys.stderr)
    if error is not None:
        raise error
    return []


def ENA(identifier: str, group_by: str, filter: Optional[SampleFilter] = None, use_ftp: bool = False, use_aspera: bool = False, layout: str=AUTO, strict: bool = False) -> List[Sample]:
    """A Constructor of Sample objects extracted from a public project present in EMBL-EBI ENA https://www.ebi.ac.uk/ena/
    - identifier: the project accession from which the Samples are created,
    - group_by: how to group data information in what constitutes a base object, is the sample based upon the sample_accession, or the run_accession, or grouped by another variable,
    - filter: See SampleFilter on how to use this,
    - use_ftp: Force FTP transport in scitq URI (scitq provides sane defaults otherwise),
    - use_aspera: Force Aspera transport in scitq URI (scitq provides sane defaults otherwise),
    - layout: Specify layout (PAIRED/SINGLE) manually - if set to SINGLE, takes only r1 read if the real layout is PAIRED, default to AUTO (layout is inferred).
    - strict: list from ENA only. By default, when ENA errors or lists no run, the runs are listed from SRA instead (same samples, same run+fastq:// URIs).
    """
    if group_by not in ALLOWED_FIELDS:
        raise ValueError(f"Invalid group_by field: {group_by}. Must be one of {ALLOWED_FIELDS}")
    data = [_filter_fields(r) for r in _list_runs(identifier, "ena", strict)]
    if filter:
        data = [r for r in data if filter.matches(r)]
    return _group_samples(data, group_by, download_method='ena-aspera' if use_aspera else 'ena-ftp' if use_ftp else '', layout=layout)


def SRA(identifier: str, group_by: str, filter: Optional[SampleFilter] = None, layout: str=AUTO, download_method: str="sra-aws", strict: bool = False) -> List[Sample]:
    """A Constructor of Sample objects extracted from a public project present in NIH NCBI SRA https://www.ncbi.nlm.nih.gov/sra
    - identifier: the project accession from which the Samples are created,
    - group_by: how to group data information in what constitutes a base object, is the sample based upon the sample_accession, or the run_accession, or grouped by another variable,
    - filter: See SampleFilter on how to use this,
    - layout: Specify layout (PAIRED/SINGLE) manually - if set to SINGLE, takes only r1 read if the real layout is PAIRED, default to AUTO (layout is inferred).
    - download_method: specify the download method to use for FASTQ retrieval. Options are 'sra-tools' or 'sra-aws'.
    - strict: list from SRA only. By default, when SRA errors or lists no run, the runs are listed from ENA instead.
    """
    if group_by not in ALLOWED_FIELDS:
        raise ValueError(f"Invalid group_by field: {group_by}. Must be one of {ALLOWED_FIELDS}")
    data = [_filter_fields(r) for r in _list_runs(identifier, "sra", strict)]
    if filter:
        data = [r for r in data if filter.matches(r)]
    return _group_samples(data, group_by, download_method=download_method, layout=layout)

# -----------------------------
# FASTQ discovery on top of URI
# -----------------------------

_READ_REGEX = re.compile(r".*(1|2)\.f.*q(\.gz)?$", re.IGNORECASE)


def find_sample_parity(fastqs: List[str]) -> Dict[str, Any]:
    """classify a sample as PAIRED/SINGLE/UNKNOWN based on FASTQ names"""
    r1_list: List[str] = []
    r2_list: List[str] = []
    extras: List[str] = []
    for fq in fastqs:
        m = _READ_REGEX.match(fq)
        if m:
            if m.group(1) == "1":
                r1_list.append(fq)
            elif m.group(1) == "2":
                r2_list.append(fq)
            else:
                extras.append(fq)
        else:
            extras.append(fq)
    nR1, nR2 = len(r1_list), len(r2_list)
    if nR1 == nR2 and nR1 > 0:
        detected = PAIRED
    elif (nR1 == 0 and nR2 == 0) or (nR1 > 0 and nR2 == 0) or (nR2 > 0 and nR1 == 0):
        detected = SINGLE
    else:
        detected = UNKNOWN  # nR1>0, nR2>0, nR1!=nR2
    return {
        "detected": detected,
        "R1": r1_list,
        "R2": r2_list,
        "extras": extras,
        "nR1": nR1,
        "nR2": nR2,
    }

def FASTQ(
    roots: Iterable[str] | str,
    *,
    group_by: str = "folder",             # "folder", "pattern.<name>", or "none"
    layout: Literal["AUTO", "PAIRED", "SINGLE"] = AUTO,
    only_read1: Optional[bool] = None,     # auto-applies when layout==‘single’ and sample is detected PAIRED
    strict_pairs: bool = False,
    allow_unknown: bool = True,            # if False, drop UNKNOWN when aligning to SINGLE
    study_vote: Literal["majority", "all"] = "majority",
    filter: Optional[str] = None,
    pattern: Optional[str] = None,
) -> List[Sample]:
    """
    High-level FASTQ source on top of URI.find().

    Returns a list of sample dicts with keys:
      - sample_accession, project_accession
      - detected_layout: 'PAIRED' | 'SINGLE' | 'UNKNOWN'
      - library_layout: 'PAIRED' | 'SINGLE' (post-alignment)
      - reads: { 'R1': [...], 'R2': [...] } when effective_layout == 'PAIRED'
      - fastqs: list[str] (final selection after enforcement)
    """

    # Normalize roots to a list for URI.find
    if isinstance(roots, str):
        roots_list = [roots]
    else:
        roots_list = list(roots)

    # Build field_map for URI.find consistent with user's conventions
    field_map: Dict[str, str] = {
        "fastqs": "file.uris",
    }
    # group id resolution
    if group_by == "folder":
        field_map.update({
            "sample_accession": "folder.name",
            "project_accession": "folder.basename",
        })
    elif group_by.startswith("pattern."):
        group_name = group_by.split(".", 1)[1]
        field_map.update({
            "sample_accession": f"file.pattern.{group_name}",
            "project_accession": "folder.basename",  # may be Undefined if not meaningful
        })
    elif group_by == "none":
        field_map.update({
            "sample_accession": "file.basename",
            "project_accession": "folder.basename",
        })
    else:
        raise ValueError("group_by must be 'folder', 'pattern.<name>', or 'none'")

    # Call URI.find once per root and concatenate results
    fastq_uris: List[URIObject] = []
    if filter:
        filter = filter + '.f*q.gz'
    else:
        filter = '*.f*q.gz'
    for root in roots_list:
        part = URI.find(root, group_by=group_by, pattern=pattern, filter=filter, field_map=field_map)
        # Expect `part` to be a list/iter of dicts with keys from fm
        fastq_uris.extend(list(part))

    # First pass: classify per-sample (collect tuples)
    classified_samples: List[Dict[str, Any]] = []
    paired_count = 0
    nonpaired_count = 0

    for uri in fastq_uris:
        fastqs = list(uri.fastqs or [])
        sample_fastqs = find_sample_parity(fastqs)
        detected_layout = sample_fastqs["detected"]
        if detected_layout == "PAIRED":
            paired_count += 1
        else:
            nonpaired_count += 1
        sample = {
            "sample_accession": getattr(uri, "sample_accession", None),
            "project_accession": getattr(uri, "project_accession", None),
            "fastqs": fastqs,
            "detected_layout": detected_layout,
            "R1": sample_fastqs["R1"],
            "R2": sample_fastqs["R2"],
            "extras": sample_fastqs["extras"],
        }
        classified_samples.append(sample)

    # Decide study vote if needed
    if layout == AUTO:
        if study_vote == "all":
            study_layout = PAIRED if (paired_count > 0 and nonpaired_count == 0) else SINGLE
        else:  # majority
            study_layout = PAIRED if paired_count >= nonpaired_count else SINGLE
    elif layout == PAIRED:
        study_layout = PAIRED
    else:
        study_layout = SINGLE

    # Alignment & selection
    out: List[Sample] = []
    for sample in classified_samples:
        if layout == AUTO:
            if study_layout == SINGLE:
                sample['effective_layout'] = SINGLE
                final_fastqs = sample['fastqs']  # keep as-is
            else:  # PAIRED study
                if sample['detected_layout'] == PAIRED:
                    sample['effective_layout'] = PAIRED
                    final_fastqs = (sample["R1"] + sample["R2"]) if strict_pairs else \
                        (sample["R1"] + sample["R2"] + sample["extras"])
                    #if strict_pairs and extras:
                    #    notes.append("excluded extras (strict_pairs)")
                else:
                    sample['effective_layout'] = SINGLE
                    final_fastqs = sample['fastqs']
        elif layout == PAIRED:
            if sample["detected_layout"] != PAIRED:
                # one day print or log a warning
                continue
            else:
                sample['effective_layout'] = PAIRED
                final_fastqs = (sample["R1"] + sample["R2"]) if strict_pairs else \
                        (sample["R1"] + sample["R2"] + sample["extras"])
                #if strict_pairs and extras:
                #    notes.append("excluded extras (strict_pairs)")
        else:  # layout == SINGLE
            sample['effective_layout'] = SINGLE
            if sample["detected_layout"] == PAIRED:
                if (only_read1 or only_read1 is None)  and sample["R1"]:
                    final_fastqs = sample["R1"]
                else:
                    continue
            elif sample["detected_layout"] == SINGLE or allow_unknown:
                final_fastqs = sample["fastqs"]

        sample["library_layout"] = study_layout
        sample["fastqs"] = final_fastqs

        out.append(Sample(sample.get("sample_accession",""), [sample], from_uri=True))

    return out
