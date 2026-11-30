import { useEffect, useRef, useState } from "react";
import { apiUrl } from "@/api";
import type { StatsFrame, StatsReading } from "@/api/stats";
import { pushReading, type MemoryPoint } from "./stats";

export type StatsLink = "connecting" | "live" | "reconnecting";

export interface StatsState {
  reading: StatsReading | null;
  history: MemoryPoint[];
  link: StatsLink;
  /** Why the latest frame carried no reading, in the server's words; null when it did. */
  error: string | null;
  /** The source cannot be asked: it runs no tools. */
  unavailable: boolean;
}

/**
 * brain_stats as the server sends it over /api/stats/stream. The browser
 * reconnects the stream by itself; the reading on screen stays while it does,
 * and when a frame says the read failed.
 */
export function useStats(): StatsState {
  const [reading, setReading] = useState<StatsReading | null>(null);
  const [history, setHistory] = useState<MemoryPoint[]>([]);
  const [link, setLink] = useState<StatsLink>("connecting");
  const [error, setError] = useState<string | null>(null);
  const [unavailable, setUnavailable] = useState(false);
  const last = useRef<StatsReading | null>(null);

  useEffect(() => {
    const source = new EventSource(apiUrl("api/stats/stream"));
    source.onopen = () => setLink("live");
    source.onerror = () => setLink("reconnecting");
    source.addEventListener("stats", (ev) => {
      let frame: StatsFrame;
      try {
        frame = JSON.parse((ev as MessageEvent<string>).data) as StatsFrame;
      } catch {
        return;
      }
      setLink("live");
      if (frame.reading) {
        const next = frame.reading;
        setHistory((h) => pushReading(h, last.current, next));
        last.current = next;
        setReading(next);
        setError(null);
        setUnavailable(false);
      } else {
        setError(frame.error ?? null);
        setUnavailable(Boolean(frame.unavailable));
        if (frame.unavailable) source.close();
      }
    });
    return () => source.close();
  }, []);

  return { reading, history, link, error, unavailable };
}
