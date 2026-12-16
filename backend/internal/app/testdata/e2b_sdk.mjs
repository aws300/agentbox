// Drives agentbox through the official E2B JavaScript SDK. Run by TestE2BSDK
// (e2b_sdk_test.go), which sets E2B_DOMAIN, E2B_API_KEY (an agentbox access
// token) and NODE_EXTRA_CA_CERTS. It prints one JSON object per step and
// exits 1 when a step of the declared subset fails; steps marked "extra" are
// reported and do not fail the run.
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { CommandExitError, Sandbox } from 'e2b'

const template = process.env.AGENTBOX_E2B_TEMPLATE || 'base'
const noEnvs = process.env.AGENTBOX_E2B_NO_ENVS === '1'
let failed = false

async function step(name, fn, extra = false) {
  try {
    console.log(JSON.stringify({ step: name, ok: true, detail: await fn() }))
  } catch (e) {
    console.log(JSON.stringify({ step: name, ok: false, extra, error: `${e?.name}: ${e?.message}`.slice(0, 600) }))
    if (!extra) failed = true
  }
}

function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${JSON.stringify(what)}`)
}

const require = createRequire(import.meta.url)
const pkg = JSON.parse(readFileSync(require.resolve('e2b/package.json'), 'utf8'))
console.log(JSON.stringify({ sdk: 'e2b (javascript)', version: pkg.version }))

let sbx

await step('create', async () => {
  sbx = await Sandbox.create(template, {
    timeoutMs: 120_000,
    envs: noEnvs ? undefined : { GREETING: 'hello' },
    metadata: { suite: 'agentbox' },
  })
  return sbx.sandboxId
})

if (!sbx) process.exit(1)

await step('commands.run', async () => {
  const r = await sbx.commands.run('echo "$GREETING from the box"; echo err >&2', {
    envs: noEnvs ? { GREETING: 'hello' } : undefined,
  })
  check(r.exitCode === 0 && r.stdout === 'hello from the box\n' && r.stderr === 'err\n', r)
  return r.stdout.trim()
})

await step('commands.run exit code', async () => {
  try {
    await sbx.commands.run('exit 7')
  } catch (e) {
    check(e instanceof CommandExitError && e.exitCode === 7, e?.exitCode)
    return 7
  }
  throw new Error('no CommandExitError')
})

await step('commands.run streaming', async () => {
  const out = []
  await sbx.commands.run('for i in 1 2 3; do echo $i; sleep 0.2; done', { onStdout: (d) => out.push(d) })
  check(out.join('') === '1\n2\n3\n', out)
  return out.length
})

await step('files.write/read', async () => {
  const info = await sbx.files.write('hello.txt', 'héllo wörld')
  check((await sbx.files.read('hello.txt')) === 'héllo wörld', 'text')
  const blob = new Uint8Array(16384).map((_, i) => i % 256)
  await sbx.files.write('dir/sub/b.bin', blob.buffer)
  const back = await sbx.files.read('dir/sub/b.bin', { format: 'bytes' })
  check(back.length === blob.length && back.every((v, i) => v === blob[i]), 'bytes')
  return info.path
})

await step('files.list', async () => {
  const names = (await sbx.files.list('.')).map((e) => e.name).sort()
  check(names.includes('hello.txt') && names.includes('dir'), names)
  return names
})

await step('files.remove', async () => {
  check(await sbx.files.exists('hello.txt'), 'exists before')
  await sbx.files.remove('hello.txt')
  check(!(await sbx.files.exists('hello.txt')), 'exists after')
  await sbx.files.remove('dir')
  return 'removed'
})

await step('setTimeout / getInfo', async () => {
  await sbx.setTimeout(300_000)
  return (await sbx.getInfo()).endAt
})

await step('isRunning', async () => {
  check((await sbx.isRunning()) === true, 'isRunning')
  return true
})

await step('Sandbox.connect', async () => {
  const other = await Sandbox.connect(sbx.sandboxId)
  const r = await other.commands.run('echo again')
  check(r.stdout === 'again\n', r.stdout)
  return true
})

await step(
  'commands background/list/kill',
  async () => {
    const h = await sbx.commands.run('sleep 60', { background: true })
    const pids = (await sbx.commands.list()).map((p) => p.pid)
    check(pids.includes(h.pid), pids)
    check((await sbx.commands.kill(h.pid)) === true, 'kill')
    return h.pid
  },
  true
)

await step('kill', async () => {
  await sbx.kill()
  check((await sbx.isRunning()) === false, 'isRunning after kill')
  return 'killed'
})

process.exit(failed ? 1 : 0)
