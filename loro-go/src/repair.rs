//! Repairs a history in which a change does not descend from its own peer's
//! previous op. Loro 1.19 and later refuse such a change on import ("its deps
//! do not include X in their causal history, so it skips counters of its
//! peer"). The repair moves the deps of the one change that hides the
//! predecessor onto it. Op IDs, timestamps and op content stay; Loro derives
//! lamports from deps on import, so the moved change and its descendants get
//! higher ones.
//!
//! Works on the owned `JsonSchema` structs, so no JSON text is produced and
//! floats stay exact.

use std::collections::{HashMap, HashSet};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::Arc;

use loro::{ExportMode, Frontiers, JsonSchema, LoroDoc, LoroValue, VersionVector, ID};
use uniffi::Handle;

const OK: i32 = 0;
const ERR_UNSUPPORTED: i32 = 1;
const ERR_AMBIGUOUS: i32 = 2;
const ERR_REBUILD: i32 = 3;
const ERR_CONTENT: i32 = 4;
const ERR_PANIC: i32 = 5;
const ERR_IMPORT: i32 = 6;

#[repr(C)]
pub struct LoroGoRepairResult {
    /// uniffi handle of the repaired `LoroDoc`, owned by the caller; 0 when
    /// nothing needed repairing and no updates were passed, or on error.
    pub doc: u64,
    pub repaired: u64,
    /// The repaired history replays to other content than the source shows,
    /// and the document carries the source's state instead.
    pub content_kept: u8,
    /// The document holds changes waiting for a dependency it does not have.
    pub pending: u8,
    pub error_code: i32,
    pub error_msg: *mut u8,
    pub error_len: usize,
}

struct Failure {
    code: i32,
    msg: String,
}

impl Failure {
    fn new(code: i32, msg: impl Into<String>) -> Self {
        Self {
            code,
            msg: msg.into(),
        }
    }
}

fn rebuild(e: impl ToString) -> Failure {
    Failure::new(ERR_REBUILD, e.to_string())
}

/// # Safety
/// `doc` is a cloned uniffi handle this call consumes. `data` holds the
/// `count` updates back to back, and `lens` their lengths.
#[no_mangle]
pub unsafe extern "C" fn loro_go_repair_history(
    doc: u64,
    data: *const u8,
    lens: *const usize,
    count: usize,
    keep_content: u8,
) -> LoroGoRepairResult {
    let src: Arc<loro_ffi::LoroDoc> = Handle::from_raw_unchecked(doc).into_arc();
    let mut updates = Vec::with_capacity(count);
    let mut at = data;
    for i in 0..count {
        let n = *lens.add(i);
        updates.push(std::slice::from_raw_parts(at, n));
        at = at.add(n);
    }
    let outcome = catch_unwind(AssertUnwindSafe(|| {
        repair_history(&src, &updates, keep_content != 0)
    }));
    drop(src);

    let mut result = LoroGoRepairResult {
        doc: 0,
        repaired: 0,
        content_kept: 0,
        pending: 0,
        error_code: OK,
        error_msg: std::ptr::null_mut(),
        error_len: 0,
    };
    let failure = match outcome {
        Ok(Ok(out)) => {
            result.repaired = out.repaired;
            result.content_kept = out.content_kept as u8;
            result.pending = out.pending as u8;
            if let Some(doc) = out.doc {
                result.doc = Handle::from_arc(doc).as_raw();
            }
            return result;
        }
        Ok(Err(f)) => f,
        Err(panic) => {
            let msg = panic
                .downcast_ref::<&str>()
                .map(|s| s.to_string())
                .or_else(|| panic.downcast_ref::<String>().cloned())
                .unwrap_or_else(|| "panic".into());
            Failure::new(ERR_PANIC, msg)
        }
    };
    let mut msg = failure.msg.into_bytes().into_boxed_slice();
    result.error_code = failure.code;
    result.error_len = msg.len();
    result.error_msg = msg.as_mut_ptr();
    std::mem::forget(msg);
    result
}

/// # Safety
/// `data` and `len` must come from one `LoroGoRepairResult`, freed once.
#[no_mangle]
pub unsafe extern "C" fn loro_go_free_repair_error(data: *mut u8, len: usize) {
    if !data.is_null() {
        drop(Box::from_raw(std::ptr::slice_from_raw_parts_mut(data, len)));
    }
}

struct Repaired {
    doc: Option<Arc<loro_ffi::LoroDoc>>,
    repaired: u64,
    content_kept: bool,
    pending: bool,
}

fn repair_history(
    src: &Arc<loro_ffi::LoroDoc>,
    updates: &[&[u8]],
    keep_content: bool,
) -> Result<Repaired, Failure> {
    let src_doc: &LoroDoc = src;
    if src_doc.is_shallow() {
        return Err(Failure::new(ERR_UNSUPPORTED, "document is shallow"));
    }
    if src_doc.is_detached() {
        return Err(Failure::new(ERR_UNSUPPORTED, "document is detached"));
    }
    // The export would commit an open transaction past the version vector
    // read here.
    src_doc.commit();

    let mut repaired = 0u64;
    let mut content_kept = false;
    let mut doc = {
        let mut s = schema_of(src_doc)?;
        // Changes already in the history. Loro's DAG answers the causal
        // question for every change; the JSON walk below runs only for the
        // few it flags.
        let candidates = s
            .changes
            .iter()
            .enumerate()
            .filter(|(_, c)| {
                let prev = c.id.inc(-1);
                c.id.counter > 0 && !c.deps.contains(&prev)
            })
            .map(|(i, c)| {
                let deps = Frontiers::from_iter(c.deps.iter().copied());
                let vv = src_doc
                    .frontiers_to_vv(&deps)
                    .ok_or_else(|| rebuild(format!("deps of {} are not in the document", c.id)))?;
                Ok((!vv.includes_id(c.id.inc(-1))).then_some(i))
            })
            .filter_map(Result::transpose)
            .collect::<Result<Vec<_>, Failure>>()?;
        if !candidates.is_empty() {
            let h = History::new(&s)?;
            for i in candidates {
                let (deps, prev) = (s.changes[i].deps.clone(), s.changes[i].id.inc(-1));
                // An earlier repair may have fixed this change too.
                if !includes(&h.closure(&s, &deps), prev) {
                    repair_one(&mut s, &h, &deps, prev)?;
                    repaired += 1;
                }
            }
        }
        if repaired == 0 && updates.is_empty() {
            return Ok(Repaired {
                doc: None,
                repaired: 0,
                content_kept: false,
                pending: false,
            });
        }
        if repaired == 0 {
            src.fork()
        } else {
            let (doc, kept) = finish(s, src_doc, keep_content)?;
            content_kept = kept;
            doc
        }
    };
    // Ops waiting for a dependency are in neither the exported history nor a
    // snapshot.
    carry_pending(src_doc, &doc)?;

    // Updates the document refuses because a change in it hides their
    // predecessor. One update can need several repairs.
    for update in updates {
        let mut moved = HashSet::new();
        loop {
            let refused = match doc.import(update) {
                Ok(_) => break,
                Err(e) => e.to_string(),
            };
            let Some(prev) = missing_predecessor(&refused) else {
                return Err(Failure::new(ERR_IMPORT, refused));
            };
            if !moved.insert(prev) {
                return Err(rebuild(format!(
                    "the repair for {prev} did not make the update importable: {refused}"
                )));
            }
            let meta = LoroDoc::decode_import_blob_meta(update, false).map_err(rebuild)?;
            let deps: Vec<ID> = meta.start_frontiers.iter().collect();
            let current: &LoroDoc = &doc;
            let mut s = schema_of(current)?;
            let h = History::new(&s)?;
            repair_one(&mut s, &h, &deps, prev)?;
            let (next, kept) = finish(s, current, keep_content)?;
            carry_pending(current, &next)?;
            doc = next;
            content_kept |= kept;
            repaired += 1;
        }
    }

    let out: &LoroDoc = &doc;
    out.set_peer_id(src_doc.peer_id()).map_err(rebuild)?;
    let pending = out.export_pending_updates().map_err(rebuild)?.is_some();
    Ok(Repaired {
        doc: Some(doc),
        repaired,
        content_kept,
        pending,
    })
}

fn schema_of(doc: &LoroDoc) -> Result<JsonSchema, Failure> {
    doc.export_json_updates_without_peer_compression(&VersionVector::new(), &doc.oplog_vv())
        .map_err(rebuild)
}

fn carry_pending(from: &LoroDoc, to: &LoroDoc) -> Result<(), Failure> {
    if let Some(bytes) = from.export_pending_updates().map_err(rebuild)? {
        to.import(&bytes).map_err(rebuild)?;
    }
    Ok(())
}

/// Causal queries over the exported changes. Deps are read from the schema on
/// each query, so they see earlier repairs; op IDs never change.
struct History {
    /// Per peer, (first counter, end counter, change index), by counter.
    by_peer: HashMap<u64, Vec<(i32, i32, usize)>>,
}

impl History {
    fn new(s: &JsonSchema) -> Result<Self, Failure> {
        let mut by_peer: HashMap<u64, Vec<(i32, i32, usize)>> = HashMap::new();
        for (i, c) in s.changes.iter().enumerate() {
            let len = c
                .checked_op_len()
                .ok_or_else(|| rebuild(format!("change {} has an invalid length", c.id)))?;
            let end = c.id.counter + len as i32;
            by_peer.entry(c.id.peer).or_default().push((c.id.counter, end, i));
        }
        by_peer.values_mut().for_each(|v| v.sort_unstable());
        Ok(Self { by_peer })
    }

    fn change_of(&self, id: ID) -> Option<usize> {
        let l = self.by_peer.get(&id.peer)?;
        let k = l.partition_point(|(start, _, _)| *start <= id.counter);
        let (_, end, i) = *l.get(k.checked_sub(1)?)?;
        (id.counter < end).then_some(i)
    }

    /// Per peer, the last counter in the history of `from`, following deps
    /// only. Like Loro's version vectors, it counts a peer's ops below the
    /// last one as included.
    fn closure(&self, s: &JsonSchema, from: &[ID]) -> HashMap<u64, i32> {
        let mut seen = HashSet::new();
        let mut vv = HashMap::<u64, i32>::new();
        let mut stack = from.to_vec();
        while let Some(id) = stack.pop() {
            let e = vv.entry(id.peer).or_insert(-1);
            *e = (*e).max(id.counter);
            if let Some(i) = self.change_of(id) {
                if seen.insert(i) {
                    stack.extend(s.changes[i].deps.iter().copied());
                }
            }
        }
        vv
    }
}

fn includes(vv: &HashMap<u64, i32>, id: ID) -> bool {
    vv.get(&id.peer).is_some_and(|c| *c >= id.counter)
}

/// Moves the one change that hides `prev` from a change depending on `deps`
/// onto `prev`: the lowest change in the history of `deps` that the history of
/// `prev` lacks. All its deps are in the history of `prev`, so depending on
/// `prev` alone keeps them.
fn repair_one(s: &mut JsonSchema, h: &History, deps: &[ID], prev: ID) -> Result<(), Failure> {
    let known = h.closure(s, &[prev]);
    let mut stack = deps.to_vec();
    let mut seen = HashSet::new();
    let mut lowest = vec![];
    while let Some(id) = stack.pop() {
        if includes(&known, id) {
            continue;
        }
        let Some(i) = h.change_of(id) else { continue };
        if !seen.insert(i) {
            continue;
        }
        let c = &s.changes[i];
        if c.deps.iter().all(|d| includes(&known, *d)) {
            lowest.push(i);
        }
        stack.extend(c.deps.iter().copied());
    }
    let [moved] = lowest[..] else {
        return Err(Failure::new(
            ERR_AMBIGUOUS,
            format!("{} changes could hide {prev}", lowest.len()),
        ));
    };
    // The stored lamport is left as it is. Loro derives a change's lamport
    // from its deps on import, so the rebuild raises it, and its
    // descendants', above `prev`.
    s.changes[moved].deps = vec![prev];
    Ok(())
}

/// The op an import error says the history of a refused change lacks: its own
/// peer's previous op. Reads the text of the `DecodeError` in Loro's
/// `check_own_peer_deps`; repair_test.go's TestRepairHistory_RefusalText pins
/// it.
fn missing_predecessor(msg: &str) -> Option<ID> {
    let rest = msg.split("Invalid change ").nth(1)?;
    let (change, rest) = rest.split_once(": its deps do not include ")?;
    let (target, _) = rest.split_once(" in their causal history")?;
    let (change, target) = (ID::try_from(change).ok()?, ID::try_from(target).ok()?);
    (change.counter > 0 && target == change.inc(-1)).then_some(target)
}

/// Builds the document `s` describes and checks it against `src`: same
/// version, same content. With `keep`, a history that replays to other content
/// gets `src`'s state instead.
fn finish(
    s: JsonSchema,
    src: &LoroDoc,
    keep: bool,
) -> Result<(Arc<loro_ffi::LoroDoc>, bool), Failure> {
    let replayed = Arc::new(loro_ffi::LoroDoc::new());
    let d: &LoroDoc = &replayed;
    // Loro checks every change on import, so this also proves the repaired
    // history is one it accepts.
    let status = d.import_json_updates(s).map_err(rebuild)?;
    if status.pending.is_some() {
        return Err(rebuild("the repaired history has pending ops"));
    }
    if d.oplog_vv() != src.oplog_vv() {
        return Err(rebuild("the repaired history has another version vector"));
    }
    if same_content(d, src) {
        return Ok((replayed, false));
    }
    if !keep {
        return Err(Failure::new(
            ERR_CONTENT,
            "replaying the repaired history gives other content",
        ));
    }
    let bytes = splice(
        &d.export(ExportMode::Snapshot).map_err(rebuild)?,
        &src.export(ExportMode::Snapshot).map_err(rebuild)?,
    )?;
    let spliced = Arc::new(loro_ffi::LoroDoc::new());
    let d: &LoroDoc = &spliced;
    d.import(&bytes).map_err(rebuild)?;
    if d.oplog_vv() != src.oplog_vv() || !same_content(d, src) {
        return Err(rebuild("the spliced document differs from the source"));
    }
    Ok((spliced, true))
}

/// Compares deep values without empty root containers: reading a root creates
/// it with no op, so one document can have it where the other does not.
fn same_content(a: &LoroDoc, b: &LoroDoc) -> bool {
    let roots = |d: &LoroDoc| -> HashMap<String, LoroValue> {
        let LoroValue::Map(m) = d.get_deep_value() else {
            return HashMap::new();
        };
        m.iter()
            .filter(|(_, v)| match v {
                LoroValue::Map(m) => !m.is_empty(),
                LoroValue::List(l) => !l.is_empty(),
                LoroValue::String(s) => !s.is_empty(),
                _ => true,
            })
            .map(|(k, v)| (k.to_string(), v.clone()))
            .collect()
    };
    roots(a) == roots(b)
}

/// A fast snapshot: `history`'s op log with `content`'s state.
///
/// The layout is Loro's `encode_snapshot_envelope`: a 22-byte header ("loro",
/// 12 unused bytes, the xxh32 with seed "LORO" of everything from byte 20, two
/// mode bytes), then the op log, the state and the shallow root state, each
/// behind a little-endian u32 length. A normal snapshot takes its state's
/// version from the op log's frontiers, so the state needs no version of its
/// own. The caller re-imports the result and checks it.
fn splice(history: &[u8], content: &[u8]) -> Result<Vec<u8>, Failure> {
    let bad = || rebuild("unexpected snapshot layout");
    let (h, c) = (
        snapshot_sections(history).ok_or_else(bad)?,
        snapshot_sections(content).ok_or_else(bad)?,
    );
    // The same mode, a fast snapshot.
    if history[20..SNAPSHOT_HEADER] != content[20..SNAPSHOT_HEADER] {
        return Err(bad());
    }
    let mut out = history[..SNAPSHOT_HEADER].to_vec();
    for s in [h[0], c[1], h[2]] {
        out.extend_from_slice(&(s.len() as u32).to_le_bytes());
        out.extend_from_slice(s);
    }
    let sum = xxhash_rust::xxh32::xxh32(&out[20..], u32::from_le_bytes(*b"LORO"));
    out[16..20].copy_from_slice(&sum.to_le_bytes());
    Ok(out)
}

const SNAPSHOT_HEADER: usize = 22;

/// The op log, state and shallow root state sections of a fast snapshot.
fn snapshot_sections(b: &[u8]) -> Option<[&[u8]; 3]> {
    if b.get(..4)? != b"loro" {
        return None;
    }
    let mut at = SNAPSHOT_HEADER;
    let mut out = [&b[..0]; 3];
    for s in &mut out {
        let len = u32::from_le_bytes(b.get(at..at + 4)?.try_into().ok()?) as usize;
        *s = b.get(at + 4..at.checked_add(4 + len)?)?;
        at += 4 + len;
    }
    (at == b.len()).then_some(out)
}
