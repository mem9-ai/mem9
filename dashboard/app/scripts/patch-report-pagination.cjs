// Reproduce the pagination-only patch of a previously published static bundle.
// Usage: node scripts/patch-report-pagination.cjs BASELINE_JS OUTPUT_JS
const fs = require('node:fs');
const path = require('node:path');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const ts = require('typescript');
const [input, output] = process.argv.slice(2);
assert(input && output, 'Supply baseline and output bundle paths');
const baseline = fs.readFileSync(input, 'utf8');
const ast = ts.createSourceFile('baseline.js', baseline, ts.ScriptTarget.Latest, true, ts.ScriptKind.JS);
const targets = ast.statements.filter(n => ts.isFunctionDeclaration(n) && n.getText(ast).includes('/v1/memory-analysis/report/list'));
assert.equal(targets.length, 1, 'Expected one report-list function');
const old = targets[0];
const oldText = old.getText(ast);
const base = oldText.match(/\$\{([\w$]+)\}\/v1\/memory-analysis\/report\/list/)[1];
const normalizer = oldText.match(/\.map\(([\w$]+)\)/)[1];
const source = fs.readFileSync(path.join(__dirname, '../src/api/memory-analysis-reports.ts'), 'utf8');
const sourceAst = ts.createSourceFile('source.ts', source, ts.ScriptTarget.Latest, true);
const requested = sourceAst.statements.find(n => ts.isFunctionDeclaration(n) && n.name.text === 'requestMemoryAnalysisReports');
assert(requested);
const helper = fs.readFileSync(path.join(__dirname, '../src/api/memory-report-pagination.ts'), 'utf8').replace(/^export /gm, '');
const body = requested.body.getText(sourceAst).slice(1, -1).replace(/\bANALYSIS_API_BASE\b/g, base).replace(/\bnormalizeReport\b/g, normalizer);
const replacement = ts.transpileModule(`async function ${old.name.text}(spaceId: string, type?: string) {${helper}\n${body}}`, { compilerOptions: { target: ts.ScriptTarget.ES2020, module: ts.ModuleKind.None } }).outputText.trim();
const patched = baseline.slice(0, old.getStart(ast)) + replacement + baseline.slice(old.end);
assert.equal(ts.createSourceFile('patched.js', patched, ts.ScriptTarget.Latest, true, ts.ScriptKind.JS).parseDiagnostics.length, 0);
async function verify() {
  let calls = [];
  const context = { URLSearchParams, Map, Error, [base]: '/your-memory/analysis-api', [normalizer]: x => x,
    fetch: async (url, options) => { calls.push(url); assert.equal(options.headers['x-mem9-api-key'], 'test-key');
      const offset = Number(new URL(url, 'https://test.invalid').searchParams.get('offset'));
      return { ok: true, json: async () => Array.from({length: Math.min(100, 205 - offset)}, (_, i) => ({report_id: offset+i})) }; } };
  vm.createContext(context);vm.runInContext(replacement, context);
  const result = await context[old.name.text](' test-key ', 'focus_area');
  assert.equal(result.reports.length, 205);assert.equal(calls.length, 3);
  assert(calls.every(u => u.includes('limit=100') && u.includes('type=focus_area')));
  calls=[];context.fetch=async url=>{calls.push(url);return {ok:true,json:async()=>Array.from({length:100},(_,i)=>({report_id:i}))}};
  assert.equal((await context[old.name.text]('test-key')).reports.length,100);assert.equal(calls.length,2);
  context.fetch=async()=>({ok:false,status:500,json:async()=>({message:'unavailable'})});
  await assert.rejects(context[old.name.text]('test-key'), /unavailable/);
  fs.writeFileSync(output, patched);
  console.log(JSON.stringify({function:old.name.text,changedFunctionCount:1,fullHistory:205,legacyCompatibility:true,errorPropagation:true}));
}
verify().catch(e=>{console.error(e);process.exitCode=1});
