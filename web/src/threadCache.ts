// Lightweight bounded SWR/LRU cache for the read-only UI fetches (Wave 2B
// PR 2). Dependency-free and DOM-free: a Map-backed LRU (Map preserves
// insertion order, so eviction is the first key) with an optional per-key
// TTL checked via getFresh().
//
// The pre-configured instances below are the surfaces App.tsx, Composer.tsx,
// and GitPanel.tsx read from: stale-while-revalidate means a caller gets
// the cached value immediately (and may re-fetch), while getFresh() answers
// false once the TTL lapsed so the caller knows the value is stale.

export interface LRUCacheOptions {
  /** Maximum number of entries; the least-recently-used entry is evicted. */
  max: number;
  /** Default freshness window in ms for getFresh(); 0/undefined = no TTL. */
  ttlMs?: number;
}

export class LRUCache<K, V> {
  private readonly map = new Map<K, { value: V; at: number }>();
  private readonly max: number;
  private readonly ttlMs: number;

  constructor(opts: LRUCacheOptions) {
    this.max = Math.max(1, Math.floor(opts.max));
    this.ttlMs = opts.ttlMs ?? 0;
  }

  /** Number of live entries (TTL expiry is lazy; expired entries are
   *  dropped on access or overwrite, not swept in the background). */
  get size(): number {
    return this.map.size;
  }

  has(key: K): boolean {
    return this.map.has(key);
  }

  /** Read without touching recency (use with getFresh for SWR). */
  peek(key: K): V | undefined {
    return this.map.get(key)?.value;
  }

  /** Read and mark as most-recently-used. */
  get(key: K): V | undefined {
    const hit = this.map.get(key);
    if (!hit) return undefined;
    if (this.ttlMs > 0 && Date.now() - hit.at > this.ttlMs) {
      this.map.delete(key);
      return undefined;
    }
    // Touch: re-insert to move the key to the end (most-recently-used).
    this.map.delete(key);
    this.map.set(key, hit);
    return hit.value;
  }

  /** True when the entry exists and (when a TTL is configured) is fresh. */
  getFresh(key: K, ttlMs?: number): boolean {
    const hit = this.map.get(key);
    if (!hit) return false;
    const ttl = ttlMs ?? this.ttlMs;
    if (ttl > 0 && Date.now() - hit.at > ttl) {
      this.map.delete(key);
      return false;
    }
    return true;
  }

  set(key: K, value: V): void {
    // Overwrite: delete first so re-set moves the key to most-recent.
    this.map.delete(key);
    this.map.set(key, { value, at: Date.now() });
    while (this.map.size > this.max) {
      const oldest = this.map.keys().next();
      if (oldest.done) break;
      this.map.delete(oldest.value);
    }
  }

  delete(key: K): boolean {
    return this.map.delete(key);
  }

  clear(): void {
    this.map.clear();
  }
}

// Pre-configured surfaces (Wave 2B PR 2). Keys and lifetimes are the
// callers' contract: branches by project, thread-keyed surfaces/loops,
// artifact HTML by id, git diffs by thread+nonce (a fresh nonce after a
// commit is a fresh key).
export const harnessModelsCache = new LRUCache<string, unknown>({
  max: 16,
  ttlMs: 5 * 60_000,
});

export const branchesCache = new LRUCache<
  string,
  { branch: string; base_branch: string; branches: string[] }
>({ max: 32 });

export const surfaceCache = new LRUCache<string, unknown>({ max: 30 });

export const loopsCache = new LRUCache<string, unknown>({ max: 30 });

export const artifactHtmlCache = new LRUCache<string, string>({ max: 50 });

export const gitDiffCache = new LRUCache<string, unknown>({ max: 20 });
