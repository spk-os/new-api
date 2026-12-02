#!/usr/bin/env node
/**
 * WorkBuddy 5.6+ 凭据解密导出（一次性，参照 dsh-workbuddy-connect
 * src/desktop-credential-protection.ts 的 WBEV1 field framing 实现）
 *
 * 用法: node wb-export-credential.mjs <WorkBuddy-app.exe> <workbuddy-desktop.info> <out.json>
 * 输出: {"accessToken","refreshToken","uid","enterpriseId","domain"}（不打印任何 token）
 *
 * 5.12.2 起 WorkBuddy.exe 是 launcher stub（-e JS 不执行），必须传
 * versions/<版本>/WorkBuddy-app.exe（真实 electron 二进制）。
 */
import { execFile } from 'node:child_process'
import { readFileSync, writeFileSync } from 'node:fs'
import { createDecipheriv, createHash } from 'node:crypto'
import { promisify } from 'node:util'

const execFileP = promisify(execFile)
const [, , electronBin, authFile, outFile] = process.argv
if (!electronBin || !authFile || !outFile) {
  console.error('usage: node wb-export-credential.mjs <WorkBuddy-app.exe> <workbuddy-desktop.info> <out.json>')
  process.exit(1)
}

// buildAuthenticatedContextAad 转写（suite=1, field framing WBEV1）
function buildAad(keyId, suite) {
  const lenPrefixed = (value) => {
    const bytes = Buffer.from(value, 'utf8')
    const header = Buffer.allocUnsafe(4)
    header.writeUInt32BE(bytes.length)
    return Buffer.concat([header, bytes])
  }
  const suiteBytes = Buffer.allocUnsafe(4)
  suiteBytes.writeUInt32BE(suite)
  return Buffer.concat([
    Buffer.from('WB-AAD\0', 'ascii'), Buffer.from([1]),
    lenPrefixed('WBEV1'), lenPrefixed('sym-v1'), suiteBytes,
    lenPrefixed(keyId), Buffer.from([2]), Buffer.from([0]), Buffer.from([0]),
  ])
}

function openField(key, env) {
  const decipher = createDecipheriv('aes-256-gcm', key, env.nonce, { authTagLength: 16 })
  decipher.setAAD(buildAad(env.keyId, env.suite))
  decipher.setAuthTag(env.authTag)
  return Buffer.concat([decipher.update(env.ciphertext), decipher.final()]).toString('utf8')
}

function unwrap(key, value) {
  if (typeof value === 'string') return value // 未加密旧格式
  const inner = JSON.parse(Buffer.from(value.envelope, 'base64').toString('utf8'))
  return openField(key, {
    suite: inner.suite,
    keyId: inner.keyId,
    nonce: Buffer.from(inner.nonce, 'base64'),
    authTag: Buffer.from(inner.authTag, 'base64'),
    ciphertext: Buffer.from(inner.ciphertext, 'base64'),
  })
}

// 1) WorkBuddy 自带 Electron 以 RUN_AS_NODE 跑 helper，取 sealed payload
const HELPER = 'process.stdout.write(String(process._linkedBinding("electron_browser_workbuddy_storage").loggerGet()))'
const { stdout } = await execFileP(electronBin, ['-e', HELPER], {
  env: { ...process.env, ELECTRON_RUN_AS_NODE: '1' },
  timeout: 30000,
  maxBuffer: 1024 * 1024,
  windowsHide: true,
})
const payload = JSON.parse(stdout.trim())
if (!payload.atRestSecretKey) {
  console.error('helper payload missing atRestSecretKey; keys=' + Object.keys(payload).join(','))
  process.exit(2)
}
const protectorKey = createHash('sha256').update(payload.atRestSecretKey, 'utf8').digest()

// 2) 解密 workbuddy-desktop.info 的 wrapped 字段
const doc = JSON.parse(readFileSync(authFile, 'utf8'))
const auth = doc.auth ?? doc.data?.auth ?? {}
const account = doc.account ?? doc.data?.account ?? {}
const accessToken = unwrap(protectorKey, auth.accessToken)
const refreshToken = unwrap(protectorKey, auth.refreshToken)
if (!accessToken || !refreshToken) {
  console.error('decrypt failed: accessToken/refreshToken empty (keyId mismatch?)')
  process.exit(3)
}

// 3) 输出网关渠道 key 形态（uid/enterpriseId/domain 原样带入，供 X-User-Id 等头使用）
writeFileSync(outFile, JSON.stringify({
  accessToken,
  refreshToken,
  uid: account.uid ?? '',
  enterpriseId: account.enterpriseId ?? '',
  domain: auth.domain ?? account.domain ?? '',
}))
console.log('exported ok; docKeys=' + Object.keys(doc).join(',')
  + '; accountUid=' + (account.uid ?? '(none)')
  + '; enterpriseId=' + (account.enterpriseId ?? '(none)')
  + '; domain=' + (auth.domain ?? account.domain ?? '(none)'))
