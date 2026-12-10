interface BindApi<R> {
  start: () => Promise<R>;
  cancel: (state: string) => Promise<unknown>;
}

export interface BindSession<R> {
  /** The start response, or null when the session ended before the response could be used. */
  response: Promise<R | null>;
  isOpen: () => boolean;
  /** The server finished the binding, so ending the session has nothing to cancel. */
  complete: () => void;
  /** Stops using the session and cancels its server session once the start has returned. */
  end: () => void;
}

/**
 * One bind session at a time. The backend refuses a second pending SIWC bind for a
 * credential (409), so a new start waits until the previous start has returned and
 * the server session it created is cancelled. Requests time out, so the wait is bounded.
 */
export function createBindSessions() {
  let current: BindSession<unknown> | null = null;
  // Settles when the newest session holds nothing on the server.
  let released: Promise<void> = Promise.resolve();

  const begin = <R extends { state: string }>(api: BindApi<R>): BindSession<R> => {
    current?.end();
    const previous = released;
    let release!: () => void;
    released = new Promise((resolve) => (release = resolve));

    let open = true;
    let returned = false;
    let done = false;
    let state = '';
    const teardown = () => {
      if (state && !done) void api.cancel(state).then(release, release);
      else release();
    };

    const run = async (): Promise<R | null> => {
      await previous;
      if (!open) {
        release();
        return null;
      }
      let res: R;
      try {
        res = await api.start();
      } catch (error) {
        returned = true;
        release();
        if (!open) return null;
        throw error;
      }
      returned = true;
      state = res.state;
      if (!open) {
        teardown();
        return null;
      }
      return res;
    };

    const session: BindSession<R> = {
      response: run(),
      isOpen: () => open,
      complete: () => {
        done = true;
      },
      end: () => {
        if (!open) return;
        open = false;
        if (current === session) current = null;
        if (returned) teardown();
      },
    };
    current = session;
    return session;
  };

  return { begin };
}
