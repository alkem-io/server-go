'use strict';

// Run npm ci and npm test, then node rehome.cjs SOURCE_DSN_FILE MIGRATION_DSN_FILE CAPTURE_FILE_TREE [STORAGE_CONFIG_JSON
// [ABSENT_KEYS_FILE]]. The file tree must expose snapshot bodies under their legacy keys. For prepared storage, supply
// the directory from importer stage-document-snapshots and the prepared storage config to resolve legacy URI origins.
// ABSENT_KEYS_FILE lists, one per line, the legacy keys whose objects the complete inventories prove absent; importer
// import writes it. A reference to a file with no legacy record, or with such a key, is removed: it can never be served.
// The Go importer reads import_preparation.document_rewrite from the disposable migration database.

const { readFile, realpath } = require('node:fs/promises');
const path = require('node:path');
const { inflateSync } = require('node:zlib');
const headless = require('@excalidraw-yjs/excalidraw/headless');
const Y = require('yjs');
const { Client } = require('pg');

const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function documentId(locator, origins = []) {
  if (typeof locator !== 'string') return null;
  if (uuid.test(locator)) return locator.toLowerCase();
  try {
    const url = new URL(locator, 'https://migration.invalid');
    const rootRelative = url.origin === 'https://migration.invalid' && locator.startsWith('/') && !locator.startsWith('//');
    const origin = locator.match(/^(https?:\/\/[^/\\?#]+)(?=\/)/)?.[1];
    if (!rootRelative && !origins.includes(origin)) return null;
    const pathname = decodeURIComponent(url.pathname);
    const id = pathname.match(/^\/(?:api\/private\/rest\/storage\/document|api\/files|document)\/([^/]+)$/)?.[1];
    return id && uuid.test(id) ? id.toLowerCase() : null;
  } catch {
    return null;
  }
}

function indexFiles(files) {
  return new Map(files.map(file => [file.id, file.blob]));
}

function placeAssets(locators, files, origins, absent) {
  const counters = { live: locators.size, locatorless: 0, missingFile: 0, absentBytes: 0, unused: 0 };
  const assets = new Map();
  const removed = [];
  for (const [key, locator] of locators) {
    const source = documentId(locator, origins);
    if (!source) {
      counters.locatorless++;
      continue;
    }
    const blob = files.get(source);
    if (!blob || absent?.has(blob)) {
      counters[blob ? 'absentBytes' : 'missingFile']++;
      removed.push(key);
      continue;
    }
    assets.set(source, { source_id: source, file_id: source });
  }
  return { removed, assets: [...assets.values()], counters };
}

function rewriteSnapshot(bytes, files, origins = [], absent = null) {
  const scene = headless.decodeSnapshot(bytes);
  const locators = new Map(scene.elements.filter(e => e.type === 'image' && !e.isDeleted && e.fileId)
    .map(e => [e.fileId, scene.assets[e.fileId]]));
  const { removed, assets, counters } = placeAssets(locators, files, origins, absent);
  const doc = new Y.Doc();
  try {
    Y.applyUpdateV2(doc, bytes);
    const assetMap = doc.getMap(headless.FILES);
    for (const [key, locator] of assetMap) {
      if (!locators.has(key) && documentId(locator, origins)) {
        removed.push(key);
        counters.unused++;
      }
    }
    if (assets.length === 0 && removed.length === 0) return { snapshot: null, assets, counters };
    if (removed.length === 0) return { snapshot: Buffer.from(bytes), assets, counters };

    // Remove only locator map entries. Image elements keep their placeholders and arrow bindings.
    doc.transact(() => {
      for (const key of removed) assetMap.delete(key);
    });
    return { snapshot: Buffer.from(Y.encodeStateAsUpdateV2(doc)), assets, counters };
  } finally {
    doc.destroy();
  }
}

function rewriteMemo(bytes, files, origins = [], absent = null) {
  const doc = new Y.Doc();
  try {
    Y.applyUpdateV2(doc, bytes);
    const images = doc.getXmlFragment('default').querySelectorAll('image');
    const locators = new Map(images.map((image, i) => [i, image.getAttribute('src')]));
    const { removed, assets, counters } = placeAssets(locators, files, origins, absent);
    if (assets.length === 0 && removed.length === 0) return { snapshot: null, assets, counters };
    if (removed.length === 0) return { snapshot: Buffer.from(bytes), assets, counters };
    doc.transact(() => {
      // A removed image becomes its alt text, plain, in the same (inline) position.
      for (const i of removed) {
        const image = images[i];
        const parent = image.parent;
        const at = parent.toArray().indexOf(image);
        const alt = image.getAttribute('alt');
        parent.delete(at, 1);
        if (typeof alt === 'string' && alt !== '') parent.insert(at, [new Y.XmlText(alt)]);
      }
    });
    return { snapshot: Buffer.from(Y.encodeStateAsUpdateV2(doc)), assets, counters };
  } finally {
    doc.destroy();
  }
}

// readSnapshot returns a body's bytes, or null when the file tree has none: that body is counted and not rewritten. Any
// other read failure, or a name outside the tree, throws, so the preparation fails before it commits.
async function readSnapshot(root, key) {
  try {
    const filename = await realpath(path.resolve(root, key));
    if (!filename.startsWith(root + path.sep)) throw new Error('snapshot outside the file tree');
    return await readFile(filename);
  } catch (error) {
    if (error.code === 'ENOENT') return null;
    throw error;
  }
}

async function main() {
  let stage = 'arguments';
  const counts = { whiteboards: 0, memos: 0, starting_boards: 0, rewritten: 0, missing_snapshot: 0, unreadable_snapshot: 0, invalid_snapshot: 0,
    live: 0, locatorless: 0, missingFile: 0, absentBytes: 0, unused: 0 };
  const [sourceFile, migrationFile, storageRoot, legacyStorage, absentFile] = process.argv.slice(2);
  let source, migration;
  try {
    if (process.argv.length < 5 || process.argv.length > 7) throw new Error();
    const absent = absentFile ? new Set((await readFile(absentFile, 'utf8')).split('\n').filter(Boolean)) : null;
    const config = legacyStorage ? JSON.parse(await readFile(legacyStorage, 'utf8')) : {};
    const origins = (config.legacy_origins ?? []).map(value => {
      const url = new URL(value);
      if (!/^https?:\/\/[^/\\?#]+$/.test(value) || url.username || url.password || !url.hostname) throw new Error();
      return value;
    });
    stage = 'connect';
    const root = await realpath(storageRoot);
    const options = { connectionTimeoutMillis: 10000, application_name: 'alkemio-offline-whiteboard-rehome' };
    source = new Client({ ...options, connectionString: (await readFile(sourceFile, 'utf8')).trim() });
    migration = new Client({ ...options, connectionString: (await readFile(migrationFile, 'utf8')).trim() });
    await source.connect();
    await migration.connect();
    await source.query('BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY');
    await migration.query(`
      BEGIN;
      CREATE SCHEMA import_preparation;
      CREATE TABLE import_preparation.document_rewrite(
        source_table text,source_id uuid,snapshot bytea,assets jsonb NOT NULL,counts jsonb NOT NULL,refusal text,
        PRIMARY KEY(source_table,source_id));
    `);
    stage = 'read';
    const files = indexFiles((await source.query(`
      SELECT id,"externalID" blob FROM file
    `)).rows);
    const documents = (await source.query(`
      SELECT 'whiteboard' family,w.id,f."externalID" snapshot_key,NULL::text inline_snapshot
      FROM whiteboard w
      LEFT JOIN file f ON f.id=CASE WHEN pg_input_is_valid(w."contentPointer",'uuid') THEN w."contentPointer"::uuid END
      UNION ALL
      SELECT 'memo',m.id,f."externalID",NULL
      FROM memo m
      LEFT JOIN file f ON f.id=CASE WHEN pg_input_is_valid(m."contentPointer",'uuid') THEN m."contentPointer"::uuid END
      UNION ALL
      -- The shared planner places a starting board's own file uses.
      SELECT 'callout_contribution_defaults',d.id,NULL,d."whiteboardContent"
      FROM callout_contribution_defaults d JOIN callout c ON c."contributionDefaultsId"=d.id
      WHERE NULLIF(d."whiteboardContent",'') IS NOT NULL
      ORDER BY 1,2
    `)).rows;
    stage = 'rewrite';
    for (const document of documents) {
      const tally = { whiteboard: 'whiteboards', memo: 'memos', callout_contribution_defaults: 'starting_boards' };
      counts[tally[document.family]]++;
      let bytes, row, refusal;
      if (document.inline_snapshot) {
        try {
          const encoded = inflateSync(Buffer.from(document.inline_snapshot, 'base64')).toString('utf8').trim();
          bytes = Buffer.from(encoded, 'base64');
        } catch { refusal = 'invalid_snapshot'; }
      } else if (!document.snapshot_key) {
        refusal = 'missing_snapshot';
      } else {
        bytes = await readSnapshot(root, document.snapshot_key);
        if (!bytes) refusal = 'unreadable_snapshot';
      }
      if (!refusal) {
        try {
          row = document.family === 'memo' ? rewriteMemo(bytes, files, origins, absent) : rewriteSnapshot(bytes, files, origins, absent);
        } catch { refusal = 'invalid_snapshot'; }
      }
      if (refusal) counts[refusal]++;
      if (row) {
        if (row.snapshot) counts.rewritten++;
        for (const [kind, count] of Object.entries(row.counters)) counts[kind] += count;
      }
      await migration.query(`
        INSERT INTO import_preparation.document_rewrite(source_table,source_id,snapshot,assets,counts,refusal)
        VALUES($1,$2,$3,$4,$5,$6)`,
        [document.family, document.id, row?.snapshot ?? null, JSON.stringify(row?.assets ?? []), JSON.stringify(row?.counters ?? {}), refusal ?? null]);
    }
    stage = 'commit';
    await source.query('COMMIT');
    await migration.query('COMMIT');
    process.stdout.write(JSON.stringify(counts) + '\n');
  } catch {
    process.stdout.write(JSON.stringify({ failed_stage: stage, ...counts }) + '\n');
    process.exitCode = 1;
  } finally {
    if (source) await source.end().catch(() => {});
    if (migration) await migration.end().catch(() => {});
  }
}

if (require.main === module) {
  // The decoder and database client must never emit captured row values or bytes.
  for (const name of ['debug', 'error', 'info', 'log', 'warn']) console[name] = () => {};
  process.emitWarning = () => {};
  void main();
}

module.exports = { documentId, indexFiles, readSnapshot, rewriteSnapshot, rewriteMemo };
