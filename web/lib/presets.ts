// Test job presets: small JobSpecs that check the facility runs your work.
// Sent with X-IRI-Test-Job: 1, which the API honors only on a session
// token: the job is marked a test job.

export interface JobSpec {
  name?: string;
  executable?: string;
  arguments?: string[];
  directory?: string;
  environment?: Record<string, string>;
  stdout_path?: string;
  stderr_path?: string;
  resources?: { node_count?: number; process_count?: number; cpu_cores_per_process?: number; memory?: number };
  attributes?: { duration?: number; account?: string; queue_name?: string };
}

export interface Preset {
  id: string;
  title: string;
  /** One line on what it shows. */
  blurb: string;
  /** The command it runs, for display. */
  command: string;
  /** The integer parameter's name, with its bounds and default. */
  param?: string;
  min?: number;
  max?: number;
  default?: number;
  /** Offered only on resources that may run multi-node jobs. */
  multinode?: boolean;
  /** The JobSpec for parameter n. */
  spec: (n: number, facility: string) => JobSpec;
}

const mib = 1 << 20;

function base(name: string, exe: string, args: string[], seconds: number, nodes = 1): JobSpec {
  return {
    name: 'iri-test-' + name,
    executable: exe,
    arguments: args,
    stdout_path: `iri-test-${name}.out`,
    stderr_path: `iri-test-${name}.err`,
    resources: { node_count: nodes, process_count: nodes, cpu_cores_per_process: 1, memory: 128 * mib },
    attributes: { duration: seconds + 60 },
  };
}

export const presets: Preset[] = [
  {
    id: 'hello',
    title: 'Hello world',
    blurb: 'Print a greeting: checks that a job runs and its output comes back.',
    command: '/bin/echo Hello',
    spec: (_, f) => base('hello', '/bin/echo', [`Hello from ${f}!`], 0),
  },
  {
    id: 'sleep',
    title: 'Sleep',
    blurb: 'Run for a number of seconds: watch a job go from queued to running to done.',
    command: '/bin/sleep N',
    param: 'seconds',
    min: 1,
    max: 600,
    default: 30,
    spec: (n) => base('sleep', '/bin/sleep', [String(n)], n),
  },
  {
    id: 'exit',
    title: 'Exit with a code',
    blurb: 'End with an exit code: see how a failed job is reported.',
    command: '/bin/sh -c "exit N"',
    param: 'code',
    min: 0,
    max: 255,
    default: 1,
    spec: (n) => base('exit', '/bin/sh', ['-c', `exit ${n}`], 0),
  },
  {
    id: 'multinode',
    title: 'Two nodes',
    blurb: "Print each node's host name, on two nodes.",
    command: '/bin/hostname',
    multinode: true,
    spec: () => base('multinode', '/bin/hostname', [], 0, 2),
  },
];

export const testJobHeader = 'X-IRI-Test-Job';
