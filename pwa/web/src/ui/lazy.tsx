import type { ComponentType } from "preact";
import { useEffect, useState } from "preact/hooks";

/** A part of the app that loads when it is first shown, so that the first screen does not wait. */
export function lazy<P extends object>(load: () => Promise<ComponentType<P>>): ComponentType<P> {
  let ready: ComponentType<P> | null = null;
  return (props: P) => {
    const [, again] = useState(0);
    const [failed, setFailed] = useState(false);
    useEffect(() => {
      if (!ready) load().then((c) => ((ready = c), again(1)), () => setFailed(true));
    }, []);
    const Part = ready;
    return Part ? <Part {...props} /> : failed ? <p class="splash">This part did not load. Check the connection, and open the app again.</p> : null;
  };
}
