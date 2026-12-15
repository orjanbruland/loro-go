package loro

/*
#include <stdint.h>
#include <stddef.h>

typedef struct {
	uint64_t doc;
	uint64_t repaired;
	uint8_t content_kept;
	uint8_t pending;
	int32_t error_code;
	uint8_t *error_msg;
	size_t error_len;
} LoroGoRepairResult;

LoroGoRepairResult loro_go_repair_history(uint64_t doc, const uint8_t *data, const size_t *lens, size_t count, uint8_t keep_content);
void loro_go_free_repair_error(uint8_t *data, size_t len);
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

var (
	// ErrRepairUnsupported is returned for a shallow document, whose trimmed
	// history cannot be exported for the rebuild, and for a detached one.
	ErrRepairUnsupported = errors.New("loro: cannot repair a shallow or detached document")
	// ErrRepairAmbiguous is returned when not exactly one change could be the
	// one that hides a predecessor, or when the only candidate was not made
	// after it. RepairHistory does not guess.
	ErrRepairAmbiguous = errors.New("loro: cannot tell which change hides the predecessor")
	// ErrRepairRebuild is returned when exporting, rebuilding or checking the
	// repaired history fails.
	ErrRepairRebuild = errors.New("loro: history repair rebuild failed")
	// ErrRepairContentDiffers is returned when the repaired history replays to
	// other content than the source shows and keepContent is false.
	ErrRepairContentDiffers = errors.New("loro: the repaired history replays to other content")
	// ErrRepairPanic is returned when Loro panics during the repair. The
	// source document may be unusable afterwards.
	ErrRepairPanic = errors.New("loro: history repair panicked")
	// ErrRepairImport is returned when Loro refuses one of the updates for a
	// reason the repair does not handle. The message is Loro's error.
	ErrRepairImport = errors.New("loro: update refused")
)

// RepairResult describes a RepairHistory call.
type RepairResult struct {
	// Doc is the repaired document, owned by the caller. It is nil when
	// nothing needed repairing and no updates were passed. With updates it is
	// always set, even when Repaired is 0.
	Doc *LoroDoc
	// Repaired counts the changes whose deps were moved.
	Repaired uint64
	// ContentKept is true when the repaired history replays to other content
	// than the source showed, and Doc carries the source's state instead. See
	// RepairHistory.
	ContentKept bool
	// Pending is true when Doc holds changes waiting for a dependency it does
	// not have: from the source, or from an update that imported but could not
	// be applied. A snapshot of Doc leaves them out, so an update is only
	// safe to discard once it no longer shows here.
	Pending bool
}

// RepairHistory rebuilds a document whose history Loro 1.19 and later refuse
// because a change skips counters of its peer: the change's deps do not
// include its own peer's previous op in their causal history. This happens
// when one change was stored with deps that lack an edit it was really made
// after. The repair moves that change's deps onto the missing op, the
// predecessor. Op IDs, timestamps and op content are unchanged. Lamports are
// not: Loro derives a change's lamport from its deps, so the moved change
// and the changes that descend from it get higher lamports, here and on
// every copy that imports the repaired history or later edits on top of it.
// Where concurrent writes to a map key, movable list element or tree node
// are ordered by lamport, the order can change.
//
// It repairs the faults already in the document, then imports updates in
// order. When Loro refuses an update for this reason, it repairs the
// document and imports the update again; one update can need several
// repairs. An update refused for any other reason returns ErrRepairImport.
//
// It never guesses. The change it moves is the one change in the history of
// the refused change's deps that the predecessor's history lacks and whose
// own deps the predecessor's history has, and it must have a higher lamport
// than the predecessor. Anything else returns ErrRepairAmbiguous. For an
// update, the refused change's deps are taken as the update's start
// frontiers, so an update holding several concurrent changes can return
// ErrRepairAmbiguous where the changes one at a time would not. The change
// to move must already be in the document: when it arrives in the same
// update as the change it hides, RepairHistory returns ErrRepairAmbiguous.
//
// Loro checks the rebuilt history on import, and RepairHistory checks that
// its version vector and deep value match the source's, comparing deep
// values without empty root containers, because reading a root creates it
// with no op. Moving a change can reorder concurrent edits, such as two
// inserts at one list position, when the history is replayed, so the content
// can differ. Then RepairHistory returns ErrRepairContentDiffers, unless
// keepContent is true: it combines the repaired history with the source's
// stored state, so Doc shows what the source showed, and sets ContentKept.
// Such a document's state is not what its history replays to, and the two
// drift apart:
//   - A copy that loads its full history, and Doc itself after a checkout
//     away and back, shows the replayed content.
//   - Loro places a list or text edit by its position in the history, so an
//     edit to a reordered container can land on another element than on the
//     copy that made it, and another again on a copy that loaded the history.
//
// Treat ContentKept as a document that needs attention, not a finished
// repair.
//
// Doc carries the source's peer ID and pending changes. The source document
// is left as it was, apart from committing an open transaction. Document
// configuration (text styles, timestamp recording, merge interval) is not
// copied. Doc and copies of the unrepaired history keep syncing both ways
// with updates exported from each other's version vector. A snapshot or
// other import that brings the moved change from the other side fails with
// UsedOpId, because the same op ID has other deps.
//
// Shallow and detached documents return ErrRepairUnsupported.
func (d *LoroDoc) RepairHistory(keepContent bool, updates ...[]byte) (RepairResult, error) {
	// One buffer for all updates, with a byte at the end so its first
	// element can be addressed when there are none.
	size := 1
	for _, u := range updates {
		size += len(u)
	}
	data := make([]byte, 0, size)
	lens := make([]C.size_t, 0, len(updates)+1)
	for _, u := range updates {
		data = append(data, u...)
		lens = append(lens, C.size_t(len(u)))
	}
	data, lens = append(data, 0), append(lens, 0)
	var keep C.uint8_t
	if keepContent {
		keep = 1
	}
	handle := d.ffiObject.incrementPointer("*LoroDoc")
	defer d.ffiObject.decrementPointer()
	res := C.loro_go_repair_history(handle, (*C.uint8_t)(unsafe.Pointer(&data[0])), &lens[0], C.size_t(len(updates)), keep)

	if res.error_code != 0 {
		msg := C.GoStringN((*C.char)(unsafe.Pointer(res.error_msg)), C.int(res.error_len))
		C.loro_go_free_repair_error(res.error_msg, res.error_len)
		var base error
		switch res.error_code {
		case 1:
			base = ErrRepairUnsupported
		case 2:
			base = ErrRepairAmbiguous
		case 4:
			base = ErrRepairContentDiffers
		case 5:
			base = ErrRepairPanic
		case 6:
			base = ErrRepairImport
		default:
			base = ErrRepairRebuild
		}
		return RepairResult{}, fmt.Errorf("%w: %s", base, msg)
	}

	out := RepairResult{
		Repaired:    uint64(res.repaired),
		ContentKept: res.content_kept != 0,
		Pending:     res.pending != 0,
	}
	if res.doc != 0 {
		out.Doc = FfiConverterLoroDocINSTANCE.Lift(res.doc)
	}
	return out, nil
}
