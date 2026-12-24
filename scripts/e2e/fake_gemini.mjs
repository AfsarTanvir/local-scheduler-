// A fake Gemini generateContent API for the browser test. The first turn
// asks for the list_jobs tool; after the tool's result it answers with the
// job names it was given, so the page shows data that went through the tool.
// Usage: node fake_gemini.mjs <port>
import { createServer } from 'node:http'

const port = Number(process.argv[2])
createServer((req, res) => {
  let body = ''
  req.on('data', (c) => (body += c))
  req.on('end', () => {
    const contents = JSON.parse(body).contents
    const last = contents[contents.length - 1].parts
    const result = last.find((p) => p.functionResponse)
    const part = result
      ? { text: 'Jobs: ' + (result.functionResponse.response.result?.rows ?? []).map((j) => j.name).join(', ') }
      : { functionCall: { id: 'c1', name: 'list_jobs', args: {} }, thoughtSignature: 'fake' }
    res.setHeader('Content-Type', 'application/json')
    res.end(JSON.stringify({ candidates: [{ content: { role: 'model', parts: [part] }, finishReason: 'STOP' }] }))
  })
}).listen(port, '127.0.0.1')
