import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../../shared/api/client'
import type { Attempt, AttemptRequest } from '../../shared/api/types'

const finished = new Set(['connected', 'failed', 'cancelled'])

function abortedError(): DOMException {
  return new DOMException('连接已取消。', 'AbortError')
}

/**
 * Drives one asynchronous connection attempt: start, long-poll for state
 * changes, answer prompts and cancel. Explicit cancel() terminates the backend
 * attempt; unmount cleanup aborts only local polling so React StrictMode's
 * simulated unmount does not kill a handed-over initialAttempt.
 */
export function useAttempt() {
  const [attempt, setAttempt] = useState<Attempt | null>(null)
  const active = useRef<{ id: string | null; abort: AbortController } | null>(null)

  const abortPolling = useCallback(() => {
    const current = active.current
    active.current = null
    if (!current) return
    current.abort.abort()
  }, [])

  const cancel = useCallback(() => {
    const current = active.current
    active.current = null
    if (!current) return
    current.abort.abort()
    if (current.id) {
      void api.cancelAttempt(current.id).catch(() => undefined)
    }
  }, [])

  useEffect(() => abortPolling, [abortPolling])

  const start = useCallback(
    async (
      input: AttemptRequest,
      options?: { stopOnPrompt?: boolean },
    ): Promise<Attempt> => {
      cancel()
      const abort = new AbortController()
      const token: { id: string | null; abort: AbortController } = { id: null, abort }
      active.current = token
      let view = await api.startAttempt(input, abort.signal)
      if (abort.signal.aborted || active.current !== token) {
        void api.cancelAttempt(view.id).catch(() => undefined)
        throw abortedError()
      }
      token.id = view.id
      setAttempt(view)
      while (!finished.has(view.state)) {
        if (options?.stopOnPrompt && view.state === 'prompt') {
          if (active.current === token) active.current = null
          return view
        }
        view = await api.waitAttempt(view.id, view.version, abort.signal)
        if (abort.signal.aborted || active.current !== token) {
          throw abortedError()
        }
        setAttempt(view)
      }
      if (active.current === token) active.current = null
      return view
    },
    [cancel],
  )

  const resume = useCallback(
    async (initial: Attempt): Promise<Attempt> => {
      abortPolling()
      const abort = new AbortController()
      const token: { id: string | null; abort: AbortController } = { id: initial.id, abort }
      active.current = token
      let view = initial
      setAttempt(view)
      while (!finished.has(view.state)) {
        view = await api.waitAttempt(view.id, view.version, abort.signal)
        if (abort.signal.aborted || active.current !== token) {
          throw abortedError()
        }
        setAttempt(view)
      }
      if (active.current === token) active.current = null
      return view
    },
    [abortPolling],
  )

  const answer = useCallback(
    async (accept: boolean, responses?: string[]) => {
      if (!attempt?.prompt) return
      await api.answerAttempt(attempt.id, attempt.prompt.id, accept, responses)
    },
    [attempt],
  )

  const reset = useCallback(() => {
    cancel()
    setAttempt(null)
  }, [cancel])

  return { attempt, start, resume, answer, cancel, reset }
}
