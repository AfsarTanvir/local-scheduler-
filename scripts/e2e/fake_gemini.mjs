// A fake Gemini generateContent API for the browser test. The first turn
// asks for the list_jobs tool; after the tool's result it answers with the
// job names it was given, so the page shows data that went through the tool.
// A question with "pause" in it gets a proposal to pause a job instead.
// A key starting with "refused" is refused.
// Usage: node fake_gemini.mjs <port>
import { createServer } from 'node:http'

const port = Number(process.argv[2])
createServer((req, res) => {
  if (String(req.headers['x-goog-api-key']).startsWith('refused')) {
    res.statusCode = 400
    return res.end(JSON.stringify({ error: { code: 400, status: 'INVALID_ARGUMENT', message: 'API key not valid.' } }))
  }
  let body = ''
  req.on('data', (c) => (body += c))
  req.on('end', () => {
    const contents = JSON.parse(body).contents
    const question = contents.findLast((c) => c.role === 'user' && c.parts[0].text)?.parts[0].text ?? ''
    const last = contents[contents.length - 1].parts
    const result = last.find((p) => p.functionResponse)
    let part
    if (question.includes('pause')) {
      // A change: propose it, then say it is ready to confirm.
      part = result
        ? { text: 'Ready to confirm below.' }
        : { functionCall: { id: 'c2', name: 'propose_pause_job', args: { job: 'UI check: weekday reminder' } }, thoughtSignature: 'fake' }
    } else {
      part = result
        ? { text: 'Jobs: ' + (result.functionResponse.response.result?.rows ?? []).map((j) => j.name).join(', ') }
        : { functionCall: { id: 'c1', name: 'list_jobs', args: {} }, thoughtSignature: 'fake' }
    }
    res.setHeader('Content-Type', 'application/json')
    res.end(JSON.stringify({ candidates: [{ content: { role: 'model', parts: [part] }, finishReason: 'STOP' }] }))
  })
}).listen(port, '127.0.0.1')
