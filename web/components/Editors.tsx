'use client';

// Editors for the JobSpec's lists: arguments (an ordered list of strings)
// and environment variables (names and values).

export interface Pair {
  /** A stable key for the row. */
  id: number;
  name: string;
  value: string;
}

let nextID = 1;
export const newPair = (name = '', value = ''): Pair => ({ id: nextID++, name, value });

const envName = /^[A-Za-z_][A-Za-z0-9_]*$/;

/** The problem with each row (by id), and whether any. */
export function pairProblems(pairs: Pair[]): Map<number, string> {
  const out = new Map<number, string>();
  const seen = new Map<string, number>();
  for (const p of pairs) {
    const n = p.name.trim();
    if (n === '' && p.value === '') continue;
    if (n === '') out.set(p.id, 'A variable needs a name.');
    else if (!envName.test(n)) out.set(p.id, 'Names are letters, digits and _, and do not start with a digit.');
    else if (seen.has(n)) out.set(p.id, `${n} is given twice.`);
    seen.set(n, p.id);
  }
  return out;
}

export function KeyValueEditor({
  id,
  pairs,
  onChange,
  namePlaceholder = 'NAME',
  valuePlaceholder = 'value',
}: {
  id: string;
  pairs: Pair[];
  onChange: (pairs: Pair[]) => void;
  namePlaceholder?: string;
  valuePlaceholder?: string;
}) {
  const problems = pairProblems(pairs);
  const set = (pid: number, patch: Partial<Pair>) => onChange(pairs.map((p) => (p.id === pid ? { ...p, ...patch } : p)));
  return (
    <div className="rows" id={id}>
      {pairs.map((p, i) => (
        <div key={p.id}>
          <div className="row" data-row={i}>
            <input
              className="mono"
              aria-label={`Variable ${i + 1} name`}
              placeholder={namePlaceholder}
              value={p.name}
              aria-invalid={problems.has(p.id)}
              onChange={(e) => set(p.id, { name: e.target.value })}
            />
            <span className="eq">=</span>
            <input className="mono" aria-label={`Variable ${i + 1} value`} placeholder={valuePlaceholder} value={p.value} onChange={(e) => set(p.id, { value: e.target.value })} />
            <button type="button" className="icon-button" aria-label={`Remove variable ${i + 1}`} onClick={() => onChange(pairs.filter((x) => x.id !== p.id))}>
              ✕
            </button>
          </div>
          {problems.has(p.id) && <p className="row-problem">{problems.get(p.id)}</p>}
        </div>
      ))}
      <div>
        <button type="button" className="secondary small" id={id + '-add'} onClick={() => onChange([...pairs, newPair()])}>
          + Add variable
        </button>
      </div>
    </div>
  );
}

export interface Item {
  id: number;
  value: string;
}

export const newItem = (value = ''): Item => ({ id: nextID++, value });

export function ListEditor({
  id,
  items,
  onChange,
  placeholder,
  addLabel = '+ Add',
  noun = 'item',
}: {
  id: string;
  items: Item[];
  onChange: (items: Item[]) => void;
  placeholder?: string;
  addLabel?: string;
  noun?: string;
}) {
  const move = (i: number, d: number) => {
    const j = i + d;
    if (j < 0 || j >= items.length) return;
    const next = [...items];
    [next[i], next[j]] = [next[j], next[i]];
    onChange(next);
  };
  return (
    <div className="rows" id={id}>
      {items.map((it, i) => (
        <div className="row" key={it.id} data-row={i}>
          <span className="eq num small-text">{i + 1}.</span>
          <input
            className="mono"
            aria-label={`${noun} ${i + 1}`}
            placeholder={placeholder}
            value={it.value}
            onChange={(e) => onChange(items.map((x) => (x.id === it.id ? { ...x, value: e.target.value } : x)))}
          />
          <button type="button" className="icon-button" aria-label={`Move ${noun} ${i + 1} up`} disabled={i === 0} onClick={() => move(i, -1)}>
            ↑
          </button>
          <button type="button" className="icon-button" aria-label={`Move ${noun} ${i + 1} down`} disabled={i === items.length - 1} onClick={() => move(i, 1)}>
            ↓
          </button>
          <button type="button" className="icon-button" aria-label={`Remove ${noun} ${i + 1}`} onClick={() => onChange(items.filter((x) => x.id !== it.id))}>
            ✕
          </button>
        </div>
      ))}
      <div>
        <button type="button" className="secondary small" id={id + '-add'} onClick={() => onChange([...items, newItem()])}>
          {addLabel}
        </button>
      </div>
    </div>
  );
}
