package pdbapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/voxpupuli/vx-muro/internal/collect"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/store"
	"github.com/voxpupuli/vx-muro/internal/tlsauth"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// commandVersions is the one version accepted of each command, by its name in
// the query string (the terminus replaces spaces with underscores).
var commandVersions = map[string]string{
	"replace_facts":          "5",
	"replace_catalog":        "9",
	"deactivate_node":        "3",
	"replace_catalog_inputs": "1",
}

// Reasons for vx_muro_commands_refused_total.
const (
	refusedUnsupported = "unsupported"
	refusedStoreReport = "store_report"
	refusedInvalid     = "invalid"
	refusedTooLarge    = "too_large"
	// refusedUnreadable is a spooled command that cannot be read back
	// (vx_muro_queued_commands_rejected_total only).
	refusedUnreadable = "unreadable"
	// refusedInternal is a queued command whose preparation panicked
	// (vx_muro_queued_commands_rejected_total only).
	refusedInternal = "internal"
	// refusedWriteTimeout is a queued command whose write was not committed
	// within write_timeout even alone (vx_muro_queued_commands_rejected_total
	// only; committed mode answers it 503).
	refusedWriteTimeout = "write_timeout"
)

// maxCertname is the longest certname, in bytes, a command may name. Puppet
// keeps files named after the host (<certname>.pem), and a file name takes at
// most 255 bytes, so no real certname is longer; a DNS name has at most 253.
// Commands spooled before this limit existed are not held to it.
const maxCertname = 255

// maxStaged is the most memory a catalog's staged collection records may take
// (collect.Staged.Size: 128 bytes for each resource each query matched, 1 KiB
// for each query): about two million matches. A host's catalog holds every
// resource its collections matched, at 480 bytes each against
// wire.MaxCatalogOverhead, so one that is accepted has at most 560,000: only
// many queries that match the same resources over and over get here.
const maxStaged = 256 << 20

// maxStagedText is the most JSON text the same records may take under
// command_ack queued (collect.Staged.Encoded). It is lower than maxStaged
// because the text is held up to five times while it is encoded
// (store.SpoolRowSize). A match takes 75 bytes besides its type and title. A
// host's catalog repeats the type and title of every resource it collected, in
// at least about as much text (but for <, > and &, which take six bytes here
// and one there), so the default max_request_bytes (32 MiB) keeps an ordinary
// host well under this: only queries that match the same resources over and
// over, very many titles full of those characters, or max_request_bytes raised
// well above that, get here.
const maxStagedText = 64 << 20

// memoryRetryAfter is the Retry-After, in seconds, of a request refused for
// want of memory: a command, which has waited for write_timeout already, or a
// collection query.
const memoryRetryAfter = "5"

// errTooLarge marks a body over max_request_bytes, before or after gunzip.
var errTooLarge = errors.New("too large")

// applyFunc commits a decoded command; it returns what became of it and a
// store error.
type applyFunc func(ctx context.Context, deadline time.Time) (store.CommandResult, error)

// prepareFunc does the work on a decoded command that needs no store (for
// a catalog, taking its staged collections and PrepareCatalog), once its
// certname has been checked; an error refuses the document.
type prepareFunc func() (applyFunc, error)

// senderOf is the certname of the client certificate r was sent with, ""
// without TLS, clipped. A command's certname is the host it is for, which any
// compiler may send, so its log records name the sender too.
func senderOf(r *http.Request) string {
	_, certname, _ := tlsauth.RoleOf(r, nil)
	return wire.Clip(certname)
}

// appliedLevel is the level of the record of an applied command name. A
// deactivation removes a host's data and every run sends the others, so it
// alone is logged at the default level.
func appliedLevel(name string) slog.Level {
	if name == "deactivate_node" {
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

// logDone records a command that the store is done with: applied, or ignored
// as older than what it holds. prefix is "queued " under command_ack queued,
// and took how long the command took. err is nil or store.ErrAfterPanicked,
// which only a command that was applied gives, whatever res then says.
func logDone(log *slog.Logger, m *metrics.Metrics, prefix, name, certname, sender string, res store.CommandResult, err error, took slog.Attr) {
	if err == nil && !res.Applied {
		m.CommandsIgnored.WithLabelValues(name).Inc()
		log.Warn(prefix+"command ignored: older than stored data", "command", name, "certname", certname, "sender", sender,
			"producer_timestamp", res.ProducerTimestamp.Format(timestampFormat),
			"stored_producer_timestamp", res.StoredProducerTimestamp.Format(timestampFormat))
		return
	}
	log.LogAttrs(context.Background(), appliedLevel(name), prefix+"command applied",
		slog.String("command", name), slog.String("certname", certname), slog.String("sender", sender), took)
	// A mistyped certname is recorded like any other, so that facts still on
	// their way cannot bring the host it meant to life: say so.
	if name == "deactivate_node" && res.Inserted {
		log.Warn("deactivated a host vx-muro has never seen; check the certname", "certname", certname, "sender", sender)
	}
}

// refuse answers a command with a 4xx, counted and logged. name and certname
// are as the client gave them.
func (a *api) refuse(w http.ResponseWriter, r *http.Request, code int, reason, name, certname, msg string) {
	a.m.CommandsRefused.WithLabelValues(reason).Inc()
	level := slog.LevelWarn
	if reason == refusedStoreReport {
		// Beside OpenVoxDB every run sends one.
		level = slog.LevelDebug
	}
	a.log.Log(context.Background(), level, "command refused", "command", wire.Clip(name), "certname", wire.Clip(certname),
		"sender", senderOf(r), "reason", reason, "error", msg)
	httperr.Write(w, code, msg)
}

// refuseDocument answers a command whose document could not be read: 413 when
// it is over max_request_bytes, 400 otherwise.
func (a *api) refuseDocument(w http.ResponseWriter, r *http.Request, name, version, certname string, err error) {
	who := wire.Clip(certname)
	if errors.Is(err, errTooLarge) {
		a.refuse(w, r, http.StatusRequestEntityTooLarge, refusedTooLarge, name, certname, fmt.Sprintf("command %s for %s: %v", name, who, err))
		return
	}
	a.refuse(w, r, http.StatusBadRequest, refusedInvalid, name, certname, fmt.Sprintf("invalid %s v%s document: %v", name, version, err))
}

func (a *api) command(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := strings.ReplaceAll(q.Get("command"), " ", "_")
	version, certname := q.Get("version"), q.Get("certname")
	if name == "store_report" {
		a.refuse(w, r, http.StatusBadRequest, refusedStoreReport, name, certname, "store report is not supported: vx-muro does not keep reports")
		return
	}
	if want, ok := commandVersions[name]; !ok || version != want {
		a.refuse(w, r, http.StatusBadRequest, refusedUnsupported, name, certname,
			fmt.Sprintf("command %q version %q is not supported by vx-muro", wire.Clip(name), wire.Clip(version)))
		return
	}
	if certname == "" {
		a.refuse(w, r, http.StatusBadRequest, refusedInvalid, name, certname, fmt.Sprintf("command %s: certname is required in the query string", name))
		return
	}
	if len(certname) > maxCertname {
		a.refuse(w, r, http.StatusBadRequest, refusedInvalid, name, certname,
			fmt.Sprintf("command %s: the certname in the query string takes %d bytes, more than %d", name, len(certname), maxCertname))
		return
	}

	// The write deadline counts from here, so it includes the time to receive
	// and decode the body: the terminus's server_url_timeout (30 s) runs from
	// the start of the upload, so write_timeout must bound the whole exchange,
	// not just the commit, to answer 503 before the terminus gives up.
	start := time.Now()
	who, sender := wire.Clip(certname), senderOf(r)
	mem := &commandMemory{mem: a.mem, m: a.m, ctx: r.Context(), deadline: start.Add(a.cfg.WriteTimeout)}
	defer mem.release()
	a.limitRead(w, r, mem.deadline)
	if a.q != nil {
		a.enqueue(w, r, mem, name, version, certname)
		return
	}
	docCertname, prepare, err := a.decodeCommand(w, r, name, certname, mem)
	if err != nil {
		a.notReceived(w, r, name, version, certname, err)
		return
	}
	if docCertname != certname {
		a.refuse(w, r, http.StatusBadRequest, refusedInvalid, name, certname, certnameMismatch(name, certname, docCertname))
		return
	}
	apply, err := prepare()
	if err != nil {
		a.refuse(w, r, http.StatusBadRequest, refusedInvalid, name, certname, fmt.Sprintf("invalid %s v%s document: %v", name, version, err))
		return
	}

	res, err := apply(mem.writing(), mem.deadline)
	a.st.NoteError(err)
	a.m.CommandDuration.WithLabelValues(name).Observe(time.Since(start).Seconds())
	switch {
	case err == nil, errors.Is(err, store.ErrAfterPanicked):
		// ErrAfterPanicked is committed too: the data is stored. Only the
		// export index is behind, which the index-stale marker reports
		// (queued mode counts such a command stored).
		logDone(a.log, a.m, "", name, who, sender, res, err, slog.Float64("duration_seconds", time.Since(start).Seconds()))
		writeJSON(w, http.StatusOK, map[string]string{"uuid": uuid.NewV4().String()})
	case errors.Is(err, store.ErrWriteTimeout):
		a.m.WriteTimeouts.Inc()
		a.log.Warn("command not committed within write_timeout", "command", name, "certname", who,
			"sender", sender, "write_timeout", a.cfg.WriteTimeout.String())
		httperr.Write(w, http.StatusServiceUnavailable,
			fmt.Sprintf("command %s for %s was not committed within write_timeout (%s)", name, who, a.cfg.WriteTimeout))
	case errors.Is(err, store.ErrClosed):
		a.log.Info("command refused while shutting down", "command", name, "certname", who, "sender", sender)
		httperr.Write(w, http.StatusServiceUnavailable, "vx-muro is shutting down")
	case r.Context().Err() != nil:
		// The client is gone and the job was abandoned.
		a.clientGone(w, r, "client went away before the command committed", name, who, err)
	default:
		a.log.Error("command failed", "command", name, "certname", who, "sender", sender, "error", err)
		httperr.Write(w, http.StatusInternalServerError, fmt.Sprintf("command %s for %s failed: internal error", name, who))
	}
}

// limitRead ends reading r's body at deadline, unless the server ends it
// sooner itself (http.Server.ReadTimeout): a client that stalls keeps what it
// has sent in memory. HTTP/1.1 clears a connection's read deadline once the
// body is read and sets it anew for the next request; HTTP/2 has one for each
// stream. Without a body HTTP/1.1 is already waiting for the client to leave,
// which a deadline would look like.
func (a *api) limitRead(w http.ResponseWriter, r *http.Request, deadline time.Time) {
	_, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if _, limit := a.readLimit(r); !ok || r.Body == http.NoBody || limit < a.cfg.WriteTimeout {
		return
	}
	if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil {
		a.log.Warn("limiting the time to read a command failed", "error", err)
	}
}

// readLimit is what ends reading r's body, and after how long: write_timeout,
// or the server's read timeout if that is shorter.
func (a *api) readLimit(r *http.Request) (string, time.Duration) {
	srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
	if ok && srv.ReadTimeout > 0 && srv.ReadTimeout < a.cfg.WriteTimeout {
		return "the read timeout", srv.ReadTimeout
	}
	return "write_timeout", a.cfg.WriteTimeout
}

// notReceived answers a command whose body could not be read and decoded.
func (a *api) notReceived(w http.ResponseWriter, r *http.Request, name, version, certname string, err error) {
	who, sender := wire.Clip(certname), senderOf(r)
	switch {
	case errors.Is(err, errMemoryFull):
		a.m.CommandMemoryFull.Inc()
		a.log.Warn("command refused: the commands in progress left no memory for it within write_timeout", "command", name, "certname", who,
			"sender", sender, "write_timeout", a.cfg.WriteTimeout.String())
		w.Header().Set("Retry-After", memoryRetryAfter)
		httperr.Write(w, http.StatusServiceUnavailable,
			fmt.Sprintf("command %s for %s was refused: too many commands in progress, no memory free within write_timeout (%s)", name, who, a.cfg.WriteTimeout))
	case errors.Is(err, os.ErrDeadlineExceeded):
		// The context has ended too: net/http ends it when a read fails.
		a.m.WriteTimeouts.Inc()
		limit, after := a.readLimit(r)
		a.log.Warn("command not received in time", "command", name, "certname", who, "sender", sender, "limit", limit, "after", after.String())
		httperr.Write(w, http.StatusServiceUnavailable,
			fmt.Sprintf("command %s for %s was not received within %s (%s)", name, who, limit, after))
	case r.Context().Err() != nil:
		a.clientGone(w, r, "client went away while sending the command", name, who, err)
	default:
		a.refuseDocument(w, r, name, version, certname, err)
	}
}

// clientGone logs that the client of a command that is not stored has left. It
// answers all the same: one that has only closed its sending side still reads,
// and net/http would tell it 200.
func (a *api) clientGone(w http.ResponseWriter, r *http.Request, msg, name, who string, err error) {
	a.log.Info(msg, "command", name, "certname", who, "sender", senderOf(r), "error", err)
	httperr.Write(w, http.StatusServiceUnavailable, fmt.Sprintf("command %s for %s was not stored: the connection was closed", name, who))
}

func certnameMismatch(name, certname, docCertname string) string {
	return fmt.Sprintf("command %s: certname %q in the query string does not match %q in the document", name, wire.Clip(certname), wire.Clip(docCertname))
}

// enqueue answers a command under command_ack: queued, as PuppetDB does:
// after the checks that need no look inside the document (command,
// version and certname above; content encoding and size here), it reads
// the body as sent, adds it to the spool and answers 200. The document is decoded,
// validated and prepared after the answer (prepareQueued); one that fails
// then is dropped, logged and counted. The host's staged collections are
// taken now, while they are this compile's. The answer is 503 when the
// queue has had no room by the command's deadline (as a write not committed
// by then is refused in the default mode), or is closing. Until the command is
// spooled, mem bounds what it holds.
func (a *api) enqueue(w http.ResponseWriter, r *http.Request, mem *commandMemory, name, version, certname string) {
	who, sender := wire.Clip(certname), senderOf(r)
	enc, err := a.checkHeaders(r)
	if err != nil {
		a.refuseDocument(w, r, name, version, certname, err)
		return
	}
	body := a.mem.bodies.enter()
	defer a.mem.bodies.leave(body)
	in := &receiver{c: mem, src: http.MaxBytesReader(w, r.Body, a.cfg.MaxRequestBytes), body: body}
	if _, err := io.Copy(io.Discard, in); err != nil {
		a.notReceived(w, r, name, version, certname, bodyError(err, a.cfg.MaxRequestBytes))
		return
	}
	raw, err := mem.join(body)
	if err != nil {
		a.notReceived(w, r, name, version, certname, err)
		return
	}
	size, err := documentSize(r, enc, raw, a.cfg.MaxRequestBytes)
	if err != nil {
		a.refuse(w, r, http.StatusRequestEntityTooLarge, refusedTooLarge, name, certname, fmt.Sprintf("command %s for %s: %v", name, who, err))
		return
	}
	var records []store.CollectionRecord
	if name == "replace_catalog" {
		staged, err := a.staged(certname)
		if err != nil {
			a.refuseDocument(w, r, name, version, certname, err)
			return
		}
		if staged.Size > 0 {
			if err := mem.take(store.SpoolRowSize(staged.Size, staged.Encoded)); err != nil {
				a.notReceived(w, r, name, version, certname, err)
				return
			}
		}
		records = staged.Take()
	}
	e := store.SpoolEntry{ReceivedAt: time.Now(), Command: name, Version: version, Certname: certname,
		Sender: sender, Encoding: enc, Size: size, Records: records, Body: raw}
	err = a.q.push(r.Context(), mem.deadline, e)
	a.q.spool.NoteError(err)
	switch {
	case err == nil:
		a.log.Debug("command queued", "command", name, "certname", who, "sender", sender)
		writeJSON(w, http.StatusOK, map[string]string{"uuid": uuid.NewV4().String()})
	case errors.Is(err, errQueueFull):
		a.m.CommandQueueFull.Inc()
		a.log.Warn("command not queued: the command queue stayed full for write_timeout", "command", name, "certname", who,
			"sender", sender, "command_queue_size", a.cfg.CommandQueueSize, "write_timeout", a.cfg.WriteTimeout.String())
		httperr.Write(w, http.StatusServiceUnavailable,
			fmt.Sprintf("command %s for %s was not queued: the command queue is full (command_queue_size %d bytes)", name, who, a.cfg.CommandQueueSize))
	case errors.Is(err, errQueueClosed):
		a.log.Info("command refused while shutting down", "command", name, "certname", who, "sender", sender)
		httperr.Write(w, http.StatusServiceUnavailable, "vx-muro is shutting down")
	case r.Context().Err() != nil:
		a.clientGone(w, r, "client went away before the command was queued", name, who, err)
	default:
		a.log.Error("command not spooled", "command", name, "certname", who, "sender", sender, "error", err)
		httperr.Write(w, http.StatusInternalServerError, fmt.Sprintf("command %s for %s failed: internal error", name, who))
	}
}

// documentSize is a queued command's document size decompressed, as
// X-Uncompressed-Length declares it (checkHeaders has bounded that), or as
// counted by decompressing the body when the header is absent (over
// max_request_bytes is errTooLarge, refused before the 200). A body that
// does not decompress counts as received; preparing it refuses it. The
// size is spooled with the command and is the least preparedSize gives.
func documentSize(r *http.Request, enc string, raw []byte, limit int64) (int64, error) {
	if h := r.Header.Get("X-Uncompressed-Length"); h != "" {
		return strconv.ParseInt(h, 10, 64)
	}
	if enc != "gzip" {
		return int64(len(raw)), nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return int64(len(raw)), nil
	}
	defer func() { _ = zr.Close() }() // a reader: Close only releases decoder state
	n, err := io.Copy(io.Discard, io.LimitReader(zr, limit+1))
	switch {
	case n > limit:
		return 0, fmt.Errorf("%w: body exceeds max_request_bytes %d", errTooLarge, limit)
	case err != nil:
		return int64(len(raw)), nil
	}
	return n, nil
}

// prepareQueued decodes, validates and prepares a queued command's body
// after its 200, as decodeCommand and prepare do before the answer in the
// default mode, and returns the document's decoded size. A refusal is a
// *rejection naming the reason it would have been refused for.
func (a *api) prepareQueued(e store.SpoolEntry, again bool) (applyFunc, int64, error) {
	name, version, certname, enc, raw, records := e.Command, e.Version, e.Certname, e.Encoding, e.Body, e.Records
	if want, ok := commandVersions[name]; !ok || version != want || certname == "" {
		// Only a spool row changed outside vx-muro gets here.
		return nil, 0, &rejection{reason: refusedUnreadable, err: fmt.Errorf("spooled command %q version %q for %q is not one vx-muro accepts", wire.Clip(name), wire.Clip(version), wire.Clip(certname))}
	}
	var decoded int64
	// Applied again after a rewind, an unchanged catalog was counted the
	// first time.
	unchanged := a.m.CatalogsUnchanged.Inc
	if again {
		unchanged = func() {}
	}
	docCertname, prepare, err := a.decodeBody(bytes.NewReader(raw), enc, name,
		func() []store.CollectionRecord { return records }, unchanged, &decoded)
	switch {
	case errors.Is(err, errTooLarge):
		return nil, decoded, &rejection{reason: refusedTooLarge, err: err}
	case err != nil:
		return nil, decoded, &rejection{reason: refusedInvalid, err: fmt.Errorf("invalid %s v%s document: %w", name, version, err)}
	case docCertname != certname:
		return nil, decoded, &rejection{reason: refusedInvalid, err: errors.New(certnameMismatch(name, certname, docCertname))}
	}
	apply, err := prepare()
	if err != nil {
		return nil, decoded, &rejection{reason: refusedInvalid, err: fmt.Errorf("invalid %s v%s document: %w", name, version, err)}
	}
	return apply, decoded, nil
}

// rejection is a queued command's document refused after its 200, for
// reason (a vx_muro_queued_commands_rejected_total reason).
type rejection struct {
	reason string
	err    error
}

func (r *rejection) Error() string { return r.err.Error() }
func (r *rejection) Unwrap() error { return r.err }

// decodeCommand reads and validates the body of command name within
// max_request_bytes and returns the document's certname and how to prepare
// it for commit. It takes from mem first what the body, and then decoding it,
// can hold, with the collection records staged for certname, which preparing a
// catalog takes; what the latter takes stays with mem, since the result holds
// it. A body over the limit, compressed or not, gives an error wrapping
// errTooLarge.
func (a *api) decodeCommand(w http.ResponseWriter, r *http.Request, name, certname string, mem *commandMemory) (string, prepareFunc, error) {
	enc, err := a.checkHeaders(r)
	if err != nil {
		return "", nil, err
	}
	limit := a.cfg.MaxRequestBytes
	most := limit // that is worth reading
	if name == "deactivate_node" {
		most = min(limit, wire.MaxDeactivateBytes)
	}
	raw, err := decompress(enc, http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return "", nil, bodyError(err, limit)
	}
	body := a.mem.bodies.enter()
	defer a.mem.bodies.leave(body)
	in := &receiver{c: mem, src: io.LimitReader(raw, most+1), body: body}
	// Measured as it arrives, which spares ordinary commands a second pass.
	// Finding the size of facts takes a pass of its own, and memory.
	size := receivedSizer(name)(in)
	switch {
	case body.size > limit:
		return "", nil, fmt.Errorf("%w: body exceeds max_request_bytes %d", errTooLarge, limit)
	case in.err != io.EOF:
		return "", nil, bodyError(in.err, limit)
	}
	var staged collect.Staged
	switch {
	case body.size > most: // refused by its decoder, whatever it holds
	case name == "replace_facts":
		if err := mem.take(size); err != nil {
			return "", nil, err
		}
		if err := mem.retake(wire.FactsSize(body.reader())); err != nil {
			return "", nil, err
		}
	case name == "replace_catalog":
		if staged, err = a.staged(certname); err != nil {
			return "", nil, err
		}
		size += staged.Size
		fallthrough
	default:
		if err := mem.take(size); err != nil {
			return "", nil, err
		}
	}
	return a.decodeDocument(name, body.reader(), staged.Take, a.m.CatalogsUnchanged.Inc)
}

// staged returns the collection records staged for certname, or an error if
// they are too many for one catalog. Those are dropped: the next compile stages
// its own, and would be refused for these as well. Under command_ack queued
// their text must also fit in the spool; a row larger than command_queue_size
// waits for the spool to be empty, which it may never be.
func (a *api) staged(certname string) (collect.Staged, error) {
	s := a.rec.Staged(certname)
	var err error
	switch text := min(a.maxStagedText, a.cfg.CommandQueueSize); {
	case s.Size > a.maxStaged:
		err = fmt.Errorf("too large: the %d collection queries of its compile matched %d resources, which take %d bytes, more than %d", s.Queries, s.Matches, s.Size, a.maxStaged)
	case a.q != nil && s.Encoded > text:
		err = fmt.Errorf("too large: the %d collection queries of its compile matched %d resources, which take up to %d bytes in the command spool, more than %d", s.Queries, s.Matches, s.Encoded, text)
	default:
		return s, nil
	}
	s.Drop()
	return collect.Staged{}, err
}

// bodyError is err from reading a command's body, wrapping errTooLarge when
// the body as sent is over limit.
func bodyError(err error, limit int64) error {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return fmt.Errorf("%w: body exceeds max_request_bytes %d", errTooLarge, limit)
	}
	return err
}

// decompress is raw, a body in encoding enc, decompressed. Its reader needs no
// Close.
func decompress(enc string, raw io.Reader) (io.Reader, error) {
	if enc != "gzip" {
		return raw, nil
	}
	zr, err := gzip.NewReader(raw)
	if err != nil {
		return nil, fmt.Errorf("gzip body: %w", err)
	}
	return zr, nil
}

// checkHeaders checks what a command's headers say of its body, before
// reading it: sizes within max_request_bytes (an error wrapping errTooLarge
// otherwise) and a supported content encoding, which it returns.
func (a *api) checkHeaders(r *http.Request) (string, error) {
	limit := a.cfg.MaxRequestBytes
	if h := r.Header.Get("X-Uncompressed-Length"); h != "" {
		n, err := strconv.ParseInt(h, 10, 64)
		if err != nil || n < 0 {
			return "", fmt.Errorf("X-Uncompressed-Length %q is not a byte count", wire.Clip(h))
		}
		if n > limit {
			return "", fmt.Errorf("%w: X-Uncompressed-Length %d exceeds max_request_bytes %d", errTooLarge, n, limit)
		}
	}
	if r.ContentLength > limit {
		return "", fmt.Errorf("%w: Content-Length %d exceeds max_request_bytes %d", errTooLarge, r.ContentLength, limit)
	}
	switch enc := r.Header.Get("Content-Encoding"); enc {
	case "", "identity", "gzip":
		return enc, nil
	default:
		return "", fmt.Errorf("content encoding %q is not supported", wire.Clip(enc))
	}
}

// decodeBody decodes raw, the body as sent in encoding enc, as command name,
// within max_request_bytes once decompressed (an error wrapping errTooLarge
// otherwise). unchanged is called when a catalog is found unchanged. decoded is
// set to the bytes decoded.
func (a *api) decodeBody(raw io.Reader, enc, name string, take func() []store.CollectionRecord, unchanged func(), decoded *int64) (string, prepareFunc, error) {
	limit := a.cfg.MaxRequestBytes
	src, err := decompress(enc, raw)
	if err != nil {
		return "", nil, err
	}
	body := &countingReader{r: io.LimitReader(src, limit+1)}

	certname, prepare, err := a.decodeDocument(name, body, take, unchanged)
	*decoded = body.n
	if body.n > limit {
		return "", nil, fmt.Errorf("%w: body exceeds max_request_bytes %d", errTooLarge, limit)
	}
	if err != nil {
		return "", nil, err
	}
	return certname, prepare, nil
}

// decodeDocument decodes body as command name and returns the document's
// certname and how to prepare a commit that keeps the export index in step
// through the store's after hooks, which run on the writer goroutine in
// commit order.
func (a *api) decodeDocument(name string, body io.Reader, take func() []store.CollectionRecord, unchanged func()) (string, prepareFunc, error) {
	ready := func(apply applyFunc) prepareFunc { return func() (applyFunc, error) { return apply, nil } }
	switch name {
	case "replace_facts":
		f, err := wire.DecodeFacts(body)
		if err != nil {
			return "", nil, err
		}
		return f.Certname, ready(func(ctx context.Context, deadline time.Time) (store.CommandResult, error) {
			// The hook runs only on reactivation, restoring the host's exports.
			return a.st.ReplaceFacts(ctx, deadline, f, a.idx.Apply)
		}), nil
	case "replace_catalog":
		c, err := wire.DecodeCatalog(body)
		if err != nil {
			return "", nil, err
		}
		return c.Certname, func() (applyFunc, error) {
			p, err := a.st.PrepareCatalog(c, take())
			if err != nil {
				return nil, err
			}
			return func(ctx context.Context, deadline time.Time) (store.CommandResult, error) {
				res, err := a.st.ApplyCatalog(ctx, deadline, p, func(res store.CatalogResult) { a.idx.Apply(res.Exports) })
				if err == nil && res.Unchanged {
					unchanged()
				}
				return res.CommandResult, err
			}, nil
		}, nil
	case "deactivate_node":
		d, err := wire.DecodeDeactivate(body)
		if err != nil {
			return "", nil, err
		}
		return d.Certname, ready(func(ctx context.Context, deadline time.Time) (store.CommandResult, error) {
			return a.st.Deactivate(ctx, deadline, d, a.idx.RemoveHost)
		}), nil
	case "replace_catalog_inputs":
		certname, err := decodeInputs(body)
		if err != nil {
			return "", nil, err
		}
		return certname, ready(func(context.Context, time.Time) (store.CommandResult, error) {
			return store.CommandResult{Applied: true}, nil // nothing of it is kept
		}), nil
	}
	panic("pdbapi: no decoder for accepted command " + name)
}

// preparedSize is the memory queued command e is charged before it is
// decoded: what decoding and preparing it can take, and at least its
// declared size. It reads the document through, keeping nothing, so a size
// understated by its sender, or spooled by an earlier version, does not
// matter.
func (a *api) preparedSize(e store.SpoolEntry) int64 {
	src, err := decompress(e.Encoding, bytes.NewReader(e.Body))
	if err != nil {
		return e.Size // refused when it is prepared
	}
	size := receivedSizer(e.Command)
	if e.Command == "replace_facts" {
		size = wire.FactsSize
	}
	return max(e.Size, size(io.LimitReader(src, a.cfg.MaxRequestBytes+1)))
}

// receivedSizer finds, from a document of command name as it is read, the
// memory that decoding and preparing it can take; for facts, the memory that
// finding that takes (wire.FactsSize).
func receivedSizer(name string) func(io.Reader) int64 {
	switch name {
	case "replace_facts":
		return wire.FactsScanSize
	case "replace_catalog":
		return wire.CatalogSize
	default:
		return wire.DocumentSize
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	return n, err
}

// decodeInputs checks a replace_catalog_inputs body is one JSON object and
// returns its certname; the inputs themselves are discarded.
func decodeInputs(body io.Reader) (string, error) {
	dec := json.NewDecoder(body)
	var doc struct {
		Certname string `json:"certname"`
	}
	if err := dec.Decode(&doc); err != nil {
		return "", wire.ClipError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("trailing data after the document")
	}
	return doc.Certname, nil
}
