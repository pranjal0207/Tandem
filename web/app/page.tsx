'use client'

import { useCallback, useEffect, useRef, useState } from 'react'

type Value = string | number | null
type Field = { name: string; type: string }
type Row = { id: string; values: Record<string, Value> }
type Change = { recordId: string; field: string; old: Value; new: Value }
type Entry = { seq: string; user: string; kind: string; changes: Change[]; omitted: number }
type Snapshot = { seq: string; fields: Field[]; records: Row[]; history: Entry[] }
type Proposal = { id: string; program: string; programHash: string; diffHash: string; changes: Change[] }
// approved is set when the diff on current state differs from the one approved.
type Pending = Proposal & { approved?: Change[] }

// applyEntries brings a snapshot up to date. It trims history as the server's snapshot does.
function applyEntries(snapshot: Snapshot, entries: Entry[]): Snapshot {
  const rows = new Map(snapshot.records.map((r) => [r.id, r]))
  for (const c of entries.flatMap((e) => e.changes)) {
    const row = rows.get(c.recordId)!
    rows.set(c.recordId, { ...row, values: { ...row.values, [c.field]: c.new } })
  }
  const newest = entries.toReversed().map((e) =>
    ({ ...e, changes: e.changes.slice(0, 20), omitted: Math.max(0, e.changes.length - 20) }))
  return {
    ...snapshot,
    seq: entries.at(-1)?.seq ?? snapshot.seq,
    records: [...rows.values()],
    history: [...newest, ...snapshot.history].slice(0, 20),
  }
}

function useGateway() {
  const [snapshot, setSnapshot] = useState<Snapshot>()
  const [user, setUser] = useState('')
  const [connected, setConnected] = useState(false)
  const [error, setError] = useState('')
  const [model, setModel] = useState('')
  const [busy, setBusy] = useState<'ask' | 'approve' | ''>('')
  const [pending, setPending] = useState<Pending>()
  const [notice, setNotice] = useState('')
  const socket = useRef<WebSocket>(null)

  useEffect(() => {
    let closed = false
    let retry: ReturnType<typeof setTimeout>
    const open = () => {
      const url = process.env.NEXT_PUBLIC_WS_URL ??
        `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/ws`
      const ws = new WebSocket(url)
      socket.current = ws
      ws.onopen = () => setConnected(true)
      ws.onclose = () => {
        setConnected(false)
        setBusy('')
        if (!closed) retry = setTimeout(open, 1000)
      }
      ws.onmessage = (event) => {
        const msg = JSON.parse(event.data)
        if (msg.type === 'hello') { setUser(msg.user); setModel(msg.model) }
        if (msg.type === 'snapshot') setSnapshot(msg.data)
        else if (msg.type === 'entries') setSnapshot((old) => old && applyEntries(old, msg.data.entries))
        else if (msg.type !== 'hello') setBusy('')
        if (msg.type === 'error') setError(msg.message)
        if (msg.type === 'proposal') setPending(msg.data)
        if (msg.type === 'moved') {
          if (msg.data.changes.length) setPending((old) => ({ ...msg.data, approved: old?.changes ?? [] }))
          else { setPending(undefined); setNotice('Nothing left to change, so nothing was committed.') }
        }
        if (msg.type === 'committed') { setPending(undefined); setNotice('Committed.') }
      }
    }
    open()
    return () => {
      closed = true
      clearTimeout(retry)
      socket.current?.close()
    }
  }, [])

  const send = useCallback((msg: { type: string } & Record<string, unknown>) => {
    setError('')
    if (socket.current?.readyState !== WebSocket.OPEN) {
      setError('Not connected. Try again in a moment.')
      return
    }
    if (msg.type !== 'edit') { setBusy(msg.type as 'ask' | 'approve'); setNotice('') }
    socket.current.send(JSON.stringify(msg))
  }, [])

  const discard = useCallback(() => setPending(undefined), [])

  return { snapshot, user, model, connected, error, notice, busy, pending, send, discard }
}

// Cell is uncontrolled and remounts when the stored value changes.
function Cell({ row, field, send }: { row: Row; field: Field; send: (m: object) => void }) {
  const stored = String(row.values[field.name])
  return (
    <td>
      <input
        key={stored}
        defaultValue={stored}
        aria-label={`${field.name} of ${row.id}`}
        inputMode={field.type === 'number' ? 'decimal' : 'text'}
        onKeyDown={(e) => {
          if (e.key === 'Enter') e.currentTarget.blur()
          if (e.key === 'Escape') { e.currentTarget.value = stored; e.currentTarget.blur() }
        }}
        onBlur={(e) => {
          const text = e.currentTarget.value
          if (text === stored) return
          const value = field.type === 'number' ? Number(text) : text
          if (field.type === 'number' && (text.trim() === '' || !Number.isFinite(value))) {
            e.currentTarget.value = stored
            return
          }
          send({ type: 'edit', txId: crypto.randomUUID(), recordId: row.id, field: field.name, value })
        }}
      />
    </td>
  )
}

const changeKey = (c: Change) => JSON.stringify([c.recordId, c.field, c.old, c.new])

// With approved set, rows that were not in the approved list are marked.
function ChangeTable({ changes, approved }: { changes: Change[]; approved?: Change[] }) {
  const seen = approved && new Set(approved.map(changeKey))
  return (
    <table>
      <thead><tr><th>Record</th><th>Field</th><th>Old</th><th>New</th></tr></thead>
      <tbody>
        {changes.map((c) => (
          <tr key={c.recordId + c.field} className={seen && !seen.has(changeKey(c)) ? 'differs' : undefined}>
            <td>{c.recordId}{seen && !seen.has(changeKey(c)) && <strong> (differs)</strong>}</td>
            <td>{c.field}</td>
            <td className="old">{JSON.stringify(c.old)}</td>
            <td className="new">{JSON.stringify(c.new)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

export default function Page() {
  const { snapshot, user, model, connected, error, notice, busy, pending, send, discard } = useGateway()
  const [request, setRequest] = useState('')

  return (
    <main>
      <h1>Tandem</h1>
      <p className="muted" role="status">
        {connected ? `Connected as ${user}, at change ${snapshot?.seq ?? '…'}` : 'Connecting…'}
      </p>
      {error && <p className="notice" role="alert">{error}</p>}
      {notice && <p className="notice" role="status">{notice}</p>}

      <form
        onSubmit={(e) => {
          e.preventDefault()
          discard()
          send({ type: 'ask', request })
        }}
      >
        <label htmlFor="request">Describe a bulk change. Programs are written by: {model || '…'}</label>
        <textarea id="request" rows={2} value={request} required onChange={(e) => setRequest(e.target.value)} />
        <button disabled={!connected || busy !== ''}>{busy === 'ask' ? 'Writing…' : 'Preview change'}</button>
      </form>

      {pending && (
        <section aria-labelledby="approval">
          <h2 id="approval">Review {pending.changes.length} change(s)</h2>
          {pending.approved && (
            <p className="notice" role="alert">
              The table changed after you approved, so the program now does something different. Nothing was
              committed. Rows that are new or different are marked
              {(() => {
                const now = new Set(pending.changes.map((c) => c.recordId + c.field))
                const gone = pending.approved.filter((c) => !now.has(c.recordId + c.field)).length
                return gone ? `, and ${gone} change(s) you approved are no longer made.` : '.'
              })()}
            </p>
          )}
          <details>
            <summary>Program</summary>
            <pre>{pending.program}</pre>
          </details>
          <ChangeTable changes={pending.changes} approved={pending.approved} />
          <p>
            <button
              disabled={!connected || busy !== ''}
              onClick={() => send({ type: 'approve', proposalId: pending.id, programHash: pending.programHash, diffHash: pending.diffHash })}
            >
              {busy === 'approve' ? 'Committing…' : 'Approve'}
            </button>
            <button onClick={discard}>Discard</button>
          </p>
        </section>
      )}

      {snapshot && (
        <>
          <table>
            <thead>
              <tr><th>id</th>{snapshot.fields.map((f) => <th key={f.name}>{f.name}</th>)}</tr>
            </thead>
            <tbody>
              {snapshot.records.map((row) => (
                <tr key={row.id}>
                  <th scope="row">{row.id}</th>
                  {snapshot.fields.map((f) => <Cell key={f.name} row={row} field={f} send={send} />)}
                </tr>
              ))}
            </tbody>
          </table>

          <h2>History</h2>
          {snapshot.history.map((e) => (
            <details key={e.seq}>
              <summary>
                #{e.seq} {e.kind} by {e.user}: {e.changes.length + e.omitted} change(s)
              </summary>
              <ChangeTable changes={e.changes} />
              {e.omitted > 0 && <p className="muted">{e.omitted} more not shown.</p>}
            </details>
          ))}
        </>
      )}
    </main>
  )
}
