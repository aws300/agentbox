// Drives a desktop box through the official E2B Desktop SDK for JavaScript
// (@e2b/desktop). Run by TestE2BDesktopSDK (e2b_sdk_test.go), which sets
// E2B_DOMAIN, E2B_API_KEY (an agentbox access token) and NODE_EXTRA_CA_CERTS,
// with `node --openssl-legacy-provider` (single DES, which VNC authentication
// uses). It prints one JSON object per step and exits 1 when a step fails.
// The steps are those of e2b_desktop_sdk.py, in the same order. It needs an
// image with boxd 0.5.0 (images/desktop 0.1.8).
import { createCipheriv, randomBytes } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import tls from 'node:tls'
import { Sandbox } from '@e2b/desktop'

const STREAM_PORT = Number(process.env.AGENTBOX_E2B_STREAM_PORT || '8081')
const TOKEN = process.env.E2B_API_KEY
let failed = false

async function step(name, fn, extra = false) {
  const begin = Date.now()
  try {
    const detail = await fn()
    console.log(JSON.stringify({ step: name, ok: true, seconds: (Date.now() - begin) / 1000, detail }))
  } catch (e) {
    console.log(JSON.stringify({ step: name, ok: false, extra, error: `${e?.name}: ${e?.message}`.slice(0, 600) }))
    if (!extra) failed = true
  }
}

function check(cond, what) {
  if (!cond) throw new Error(`check failed: ${typeof what === 'string' ? what : JSON.stringify(what)}`)
}

const require = createRequire(import.meta.url)
const version = (name) => JSON.parse(readFileSync(require.resolve(`${name}/package.json`), 'utf8')).version
console.log(JSON.stringify({ sdk: '@e2b/desktop (javascript)', version: version('@e2b/desktop'), e2b: version('e2b'), node: process.version }))

let d

// A program with the access token loads the page (a browser needs a ticket
// from agentbox instead: CreateBoxTicket).
async function page(url) {
  const res = await fetch(url, { headers: { Authorization: `Bearer ${TOKEN}` } })
  const body = await res.text()
  check(res.status === 200 && body.includes('noVNC'), `stream page ${res.status}`)
  check(!res.headers.get('x-frame-options'), 'the box set X-Frame-Options')
  return body.length
}

// VNC authentication: DES of the challenge, keyed with the first eight
// characters of the key, the bits of each byte reversed.
function vncResponse(key, challenge) {
  const k = Buffer.alloc(8)
  Buffer.from(key).copy(k, 0, 0, 8)
  for (let i = 0; i < 8; i++) {
    let b = k[i]
    let r = 0
    for (let j = 0; j < 8; j++) {
      r = (r << 1) | (b & 1)
      b >>= 1
    }
    k[i] = r
  }
  const des = createCipheriv('des-ecb', k, null)
  des.setAutoPadding(false)
  return Buffer.concat([des.update(challenge), des.final()])
}

// Speaks VNC to the stream the way the page does: a WebSocket to /websockify
// on the port's host, with the access token. Returns the security types the
// server offers, whether the key was accepted, and the size of what is
// streamed.
async function rfb(url, key) {
  const host = new URL(url).host
  const sock = tls.connect({ host, port: 443, servername: host })
  let raw = Buffer.alloc(0)
  let data = Buffer.alloc(0)
  let ended = false
  let wake = () => {}
  sock.on('data', (c) => {
    raw = Buffer.concat([raw, c])
    wake()
  })
  const end = () => {
    ended = true
    wake()
  }
  sock.on('end', end)
  sock.on('close', end)
  sock.on('error', end)
  const more = () =>
    new Promise((resolve, reject) => {
      if (ended) return reject(new Error('closed'))
      const timer = setTimeout(() => reject(new Error('closed')), 20_000)
      wake = () => {
        clearTimeout(timer)
        resolve()
      }
    })

  await new Promise((resolve, reject) => {
    sock.once('secureConnect', resolve)
    sock.once('error', reject)
  })
  sock.write(
    `GET /websockify HTTP/1.1\r\nHost: ${host}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n` +
      `Sec-WebSocket-Key: ${randomBytes(16).toString('base64')}\r\nSec-WebSocket-Version: 13\r\n` +
      `Sec-WebSocket-Protocol: binary\r\nAuthorization: Bearer ${TOKEN}\r\n\r\n`
  )
  while (raw.indexOf('\r\n\r\n') < 0) await more()
  const cut = raw.indexOf('\r\n\r\n')
  const status = raw.subarray(0, cut).toString().split('\r\n')[0]
  check(status.includes(' 101 '), `WebSocket: ${status}`)
  raw = raw.subarray(cut + 4)

  async function read(n) {
    while (data.length < n) {
      if (raw.length < 2) {
        await more()
        continue
      }
      let size = raw[1] & 0x7f
      let off = 2
      if (size === 126) {
        if (raw.length < 4) {
          await more()
          continue
        }
        size = raw.readUInt16BE(2)
        off = 4
      } else if (size === 127) {
        if (raw.length < 10) {
          await more()
          continue
        }
        size = Number(raw.readBigUInt64BE(2))
        off = 10
      }
      if (raw.length < off + size) {
        await more()
        continue
      }
      const op = raw[0] & 0x0f
      if (op === 8) throw new Error('closed')
      if (op <= 2) data = Buffer.concat([data, raw.subarray(off, off + size)])
      raw = raw.subarray(off + size)
    }
    const out = data.subarray(0, n)
    data = data.subarray(n)
    return out
  }
  function write(b) {
    const mask = randomBytes(4)
    const body = Buffer.from(b)
    for (let i = 0; i < body.length; i++) body[i] ^= mask[i % 4]
    sock.write(Buffer.concat([Buffer.from([0x82, 0x80 | body.length]), mask, body]))
  }

  const out = { types: [], accepted: false }
  try {
    check((await read(12)).toString() === 'RFB 003.008\n', 'not a VNC server')
    write(Buffer.from('RFB 003.008\n'))
    const n = (await read(1))[0]
    if (n === 0) return out
    out.types = [...(await read(n))]
    if (out.types.includes(2)) {
      if (key === undefined) return out
      write(Buffer.from([2]))
      write(vncResponse(key, await read(16)))
    } else if (out.types.includes(1)) {
      write(Buffer.from([1]))
    } else {
      return out
    }
    if ((await read(4)).readUInt32BE(0) !== 0) return out
    out.accepted = true
    write(Buffer.from([1])) // ClientInit: shared
    const size = await read(4)
    out.width = size.readUInt16BE(0)
    out.height = size.readUInt16BE(2)
    return out
  } catch (e) {
    if (e.message !== 'closed') throw e
    return out
  } finally {
    sock.destroy()
  }
}

await step('create (the desktop is up when create returns)', async () => {
  // The default template, "desktop". The SDK sets DISPLAY=:0 for the sandbox
  // and starts Xvfb (with this resolution) and the Xfce session itself, as
  // background commands it disconnects from; they run on.
  d = await Sandbox.create({ resolution: [1280, 800], dpi: 96, timeoutMs: 600_000 })
  return { sandbox: 'created' }
})
if (!d) process.exit(1)

await step('get_screen_size', async () => {
  const size = await d.getScreenSize()
  check(size.width === 1280 && size.height === 800, size)
  return [size.width, size.height]
})

const at = async (x, y, what) => {
  const p = await d.getCursorPosition()
  check(p.x === x && p.y === y, `${what}: ${JSON.stringify(p)}`)
}

await step('move_mouse, clicks, mouse_press/release, scroll, drag, get_cursor_position', async () => {
  await d.moveMouse(400, 300)
  await at(400, 300, 'moveMouse')
  await d.leftClick(640, 400)
  await at(640, 400, 'leftClick')
  await d.rightClick(700, 500)
  await d.press('escape')
  await d.middleClick(710, 510)
  await d.doubleClick(720, 520)
  await d.mousePress('left')
  await d.mouseRelease('left')
  await d.scroll('down', 2)
  await d.scroll('up')
  await d.drag([300, 300], [360, 340])
  await at(360, 340, 'drag')
  return [360, 340]
})

await step('wait, get_application_windows, get_current_window_id, get_window_title', async () => {
  // The image's own command, on the desktop the SDK started.
  await d.commands.run('sanddesk launch xfce4-terminal')
  await d.wait(2500)
  const windows = (await d.getApplicationWindows('xfce4-terminal')).filter(Boolean)
  check(windows.length > 0, 'no terminal window')
  const title = await d.getWindowTitle(await d.getCurrentWindowId())
  check(title.includes('Terminal'), `window title ${title}`)
  return { windows: windows.length, title }
})

await step('write (non-ASCII), press, press a combination', async () => {
  // Typed into the terminal, where `cat` writes it to a file that is read back.
  await d.write('cat > /workspace/typed.txt')
  await d.press('enter')
  await d.write('Hello from agentbox 你好')
  await d.press('enter')
  await d.press(['ctrl', 'd'])
  await d.wait(500)
  const typed = await d.files.read('/workspace/typed.txt')
  check(typed === 'Hello from agentbox 你好\n', `typed ${JSON.stringify(typed)}`)
  return typed.trim()
})

await step('open() (a background command the SDK disconnects from)', async () => {
  await d.open('/workspace')
  await d.wait(2500)
  check((await d.getApplicationWindows('thunar')).filter(Boolean).length > 0, 'no file manager window')
  return 'thunar'
})

await step('launch() (a background command the SDK disconnects from)', async () => {
  await d.launch('org.xfce.mousepad')
  await d.wait(2500)
  check((await d.getApplicationWindows('mousepad')).filter(Boolean).length > 0, 'no editor window')
  return 'mousepad'
})

const png = (b) => Buffer.from(b.subarray(0, 8)).toString('hex') === '89504e470d0a1a0a'

await step('screenshot() (reads and removes a file in /tmp)', async () => {
  const data = await d.screenshot()
  check(png(data), 'not a PNG image')
  // The SDK removes the file without waiting for it.
  await d.wait(1000)
  const left = (await d.commands.run('ls /tmp | grep -c "^screenshot-" || true')).stdout.trim()
  check(left === '0', `screenshot files left in /tmp: ${left}`)
  return { bytes: data.length }
})

await step('a background command is listed, killed, and ends at its timeout', async () => {
  const h = await d.commands.run('sleep 300', { background: true, timeoutMs: 0 })
  await h.disconnect()
  const short = await d.commands.run('sleep 300', { background: true, timeoutMs: 3000 })
  await short.disconnect()
  await d.wait(1000)
  let pids = (await d.commands.list()).map((p) => p.pid)
  check(pids.includes(h.pid) && pids.includes(short.pid), `not listed: ${h.pid}, ${short.pid} in ${pids}`)
  check(await d.commands.kill(h.pid), 'kill')
  await d.wait(4000)
  pids = (await d.commands.list()).map((p) => p.pid)
  check(!pids.includes(h.pid) && !pids.includes(short.pid), `still listed: ${pids}`)
  return { listed_after: pids.length }
})

await step('files outside the workspace: write, list and other directories refused', async () => {
  // /tmp is read and remove only; everything else stays the workspace's.
  for (const call of [
    () => d.files.write('/tmp/agentbox-test.txt', 'x'),
    () => d.files.read('/etc/passwd'),
    () => d.files.read('/tmp/../etc/passwd'),
    () => d.files.list('/tmp'),
  ]) {
    let refused = false
    try {
      await call()
    } catch {
      refused = true
    }
    check(refused, 'a file operation outside the workspace succeeded')
  }
  return 'refused'
})

await step('screenshot written to the workspace and read with files.read', async () => {
  await d.commands.run('scrot --pointer --overwrite /workspace/screen.png')
  const data = await d.files.read('/workspace/screen.png', { format: 'bytes' })
  check(png(data), 'not a PNG image')
  return { bytes: data.length }
})

await step('command exit codes, with orphans left behind', async () => {
  // The daemon collects orphans; it must still report every command's own
  // exit status.
  for (const code of [0, 1, 7, 42, 130]) {
    let got
    try {
      got = (await d.commands.run(`( ( sleep 0.1 ) & ) ; exit ${code}`)).exitCode
    } catch (e) {
      got = e.exitCode
    }
    check(got === code, `exit ${code} was reported as ${got}`)
  }
  return '0, 1, 7, 42, 130'
})

await step(`stream.start(port=${STREAM_PORT}), get_url, the page with a Bearer token, VNC over the WebSocket`, async () => {
  await d.stream.start({ port: STREAM_PORT })
  const url = d.stream.getUrl({ viewOnly: true })
  check(
    url.includes(`${STREAM_PORT}-`) && url.includes('/vnc.html') && url.includes('autoconnect=true') && url.includes('view_only=true'),
    `url shape ${new URL(url).search}`
  )
  const vnc = await rfb(url)
  check(vnc.types.length === 1 && vnc.types[0] === 1 && vnc.accepted && vnc.width === 1280 && vnc.height === 800, vnc)
  return { page_bytes: await page(url), port: STREAM_PORT, vnc }
})

await step('stream.stop, then stream.start again', async () => {
  // stop() ends x11vnc; the SDK then looks for a process of that name before
  // it starts another. An ended x11vnc left in the process table (boxd
  // before 0.5.0 did not collect it) made this fail.
  await d.stream.stop()
  await d.stream.start({ port: STREAM_PORT })
  const vnc = await rfb(d.stream.getUrl())
  check(vnc.accepted, vnc)
  return { page_bytes: await page(d.stream.getUrl()) }
})

await step('stream.start(window_id): one window is streamed', async () => {
  await d.stream.stop()
  const window = (await d.getApplicationWindows('xfce4-terminal')).filter(Boolean)[0]
  await d.stream.start({ port: STREAM_PORT, windowId: window })
  const vnc = await rfb(d.stream.getUrl())
  check(vnc.accepted && vnc.width > 0 && vnc.width < 1280 && vnc.height > 0 && vnc.height < 800, vnc)
  return { window, vnc }
})

await step('stream.start(require_auth), get_auth_key: VNC accepts the key, refuses none and a wrong one', async () => {
  await d.stream.stop()
  await d.stream.start({ port: STREAM_PORT, requireAuth: true })
  const key = d.stream.getAuthKey()
  const url = d.stream.getUrl({ authKey: key })
  check(url.includes(`password=${key}`), 'the url does not carry the key')
  await page(url)
  const withKey = await rfb(url, key)
  const without = await rfb(url)
  const wrong = await rfb(url, `wrong${key}`)
  check(withKey.types.length === 1 && withKey.types[0] === 2 && withKey.accepted, { withKey })
  check(without.types[0] === 2 && !without.accepted, { without })
  check(!wrong.accepted, { wrong })
  return { with_key: withKey, without_key: 'refused', wrong_key: 'refused' }
})

await step("stream.start() on E2B's default port 6080: starts, its address is unreachable", async () => {
  // E2B's default port, 6080, is outside what a Runtime v2 exposes. The
  // SDK's start() succeeds (the proxy listens inside the box); the address
  // getUrl() names cannot be reached. The image serves the same stream on the
  // environment's port as well.
  await d.stream.stop()
  await d.stream.start({ port: 6080, requireAuth: false })
  const url = d.stream.getUrl()
  check(url.includes('6080-'), 'url')
  const res = await fetch(url, { headers: { Authorization: `Bearer ${TOKEN}` } })
  await res.arrayBuffer()
  check(res.status !== 200, 'port 6080 answered: update the documents')
  const served = await page(url.replace('6080-', `${STREAM_PORT}-`))
  return { start: 'ok', url_6080_status: res.status, [`same_stream_on_${STREAM_PORT}`]: served }
})

await step('stream.stop', async () => {
  await d.stream.stop()
  return 'stopped'
})

await step('no defunct process is left', async () => {
  await d.wait(1500)
  const out = (await d.commands.run("ps -eo stat=,pid=,comm= | awk '$1 ~ /^Z/' | tr '\\n' ';'")).stdout.trim()
  check(out === '', `defunct processes: ${out}`)
  return 'none'
})

await step('kill', async () => d.kill())

process.exit(failed ? 1 : 0)
