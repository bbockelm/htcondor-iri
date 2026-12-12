'use client';

import type { ReactNode } from 'react';

// Small layout components shared by the pages.

/** A page's title, the line under it, and an optional trail above it. */
export function PageHead({ title, lede, crumbs, children }: { title: ReactNode; lede?: ReactNode; crumbs?: ReactNode; children?: ReactNode }) {
  return (
    <div className="page-head">
      {crumbs && <div className="crumbs">{crumbs}</div>}
      <div className="title-row">
        <h1>{title}</h1>
        {children}
      </div>
      {lede && <p className="lede">{lede}</p>}
    </div>
  );
}

/** A bordered panel with a small uppercase heading. */
export function Panel({
  title,
  aside,
  id,
  flush,
  className,
  children,
}: {
  title?: ReactNode;
  aside?: ReactNode;
  id?: string;
  flush?: boolean;
  className?: string;
  children: ReactNode;
}) {
  return (
    <section className={'panel' + (className ? ' ' + className : '')} id={id}>
      {title !== undefined && (
        <div className="panel-head">
          <h2>{title}</h2>
          {aside !== undefined && <span className="aside">{aside}</span>}
        </div>
      )}
      <div className={'panel-body' + (flush ? ' flush' : '')}>{children}</div>
    </section>
  );
}

/** A labelled input: the label, the control, then the problem or the help. */
export function Field({
  label,
  htmlFor,
  help,
  problem,
  optional,
  wide,
  id,
  children,
}: {
  label: ReactNode;
  htmlFor?: string;
  help?: ReactNode;
  problem?: string;
  optional?: boolean;
  wide?: boolean;
  id?: string;
  children: ReactNode;
}) {
  return (
    <div className={'field' + (wide ? ' wide' : '')} id={id}>
      {htmlFor ? (
        <label htmlFor={htmlFor}>
          {label}
          {optional && <span className="opt"> (optional)</span>}
        </label>
      ) : (
        <span className="field-label">
          {label}
          {optional && <span className="opt"> (optional)</span>}
        </span>
      )}
      {children}
      {problem ? (
        <p className="problem" role="alert" id={htmlFor ? htmlFor + '-problem' : undefined}>
          {problem}
        </p>
      ) : (
        help && <p className="help">{help}</p>
      )}
    </div>
  );
}

/** Secondary content, closed until asked for. */
export function Disclosure({
  summary,
  aside,
  id,
  open,
  children,
}: {
  summary: ReactNode;
  aside?: ReactNode;
  id?: string;
  open?: boolean;
  children: ReactNode;
}) {
  return (
    <details className="disclosure" id={id} open={open}>
      <summary>
        {summary}
        {aside && <span className="aside">{aside}</span>}
      </summary>
      <div className="disclosure-body">{children}</div>
    </details>
  );
}

export function Spinner({ label }: { label?: string }) {
  return <span className="spinner" role="status" aria-label={label ?? 'working'} />;
}
