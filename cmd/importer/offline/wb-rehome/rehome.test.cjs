'use strict';

const assert = require('node:assert/strict');
const test = require('node:test');
const { encodeSnapshot, decodeSnapshot } = require('@excalidraw-yjs/excalidraw/headless');
const Y = require('yjs');
const { documentId, indexFiles, readSnapshot, rewriteSnapshot, rewriteMemo } = require('./rehome.cjs');

const sources = assets => assets.map(({ source_id, file_id }) => ({ source_id, file_id }));

function publish({ snapshot, assets }, destinations = {}) {
  const bytes = assets.reduce((value, asset) =>
    value.replaceAll(asset.staging_id ?? asset.file_id, destinations[asset.source_id] ?? asset.file_id),
  snapshot.toString('latin1'));
  return Buffer.from(bytes, 'latin1');
}

test('keeps separately named file IDs even on the same blob and preserves the scene', () => {
  const foreign = '11111111-1111-4111-8111-111111111111';
  const sibling = '22222222-2222-4222-8222-222222222222';
  const local = '33333333-3333-4333-8333-333333333333';
  const other = '55555555-5555-4555-8555-555555555555';
  const elements = ['a', 'b', 'c', 'd', 'missing'].map((key, i) =>
    ({ id: `element-${key}`, type: 'image', fileId: key, index: `a${i}`, isDeleted: false }));
  const original = encodeSnapshot({
    elements, assets: { a: foreign, b: sibling, c: other, d: '/document/' + other },
    appState: { viewBackgroundColor: '#102030' },
  });
  const files = indexFiles([
    { id: foreign, bucket: 'away', blob: 'matching-blob' },
    { id: sibling, bucket: null, blob: 'matching-blob' },
    { id: local, bucket: 'own', blob: 'matching-blob' },
    { id: other, bucket: 'away', blob: 'other-blob' },
  ]);
  const result = rewriteSnapshot(original, files);
  assert.deepEqual(result.counters, { live: 5, locatorless: 1, missingFile: 0, absentBytes: 0 });
  assert.deepEqual(sources(result.assets), [
    { source_id: foreign, file_id: foreign },
    { source_id: sibling, file_id: sibling },
    { source_id: other, file_id: other },
  ]);
  const updated = decodeSnapshot(publish(result));
  const persisted = snapshot => snapshot.elements.map(({ updated, ...element }) => element);
  assert.deepEqual(persisted(updated), persisted(decodeSnapshot(original)));
  assert.deepEqual(updated.appState, decodeSnapshot(original).appState);
  assert.deepEqual({ ...updated.assets }, {
    a: foreign, b: sibling, c: other, d: other,
  });
  const native = encodeSnapshot({ elements: [elements[0]], assets: { a: foreign }, appState: {} });
  assert.deepEqual(rewriteSnapshot(native, files).snapshot, Buffer.from(native));
});

test('rehomes memo images and preserves distinct file identities, attributes and text', () => {
  const source = '11111111-1111-4111-8111-111111111111';
  const shared = ['33333333-3333-4333-8333-333333333333', '44444444-4444-4444-8444-444444444444'];
  const doc = new Y.Doc();
  const saved = new Y.Doc();
  try {
    const fragment = doc.getXmlFragment('default');
    const paragraph = new Y.XmlElement('paragraph');
    const image = new Y.XmlElement('image');
    const text = new Y.XmlText();
    fragment.push([paragraph]);
    paragraph.push([text, image]);
    text.insert(0, 'fixture memo ' + source);
    image.setAttribute('src', '/api/private/rest/storage/document/' + source);
    image.setAttribute('alt', 'fixture caption');
    for (const id of shared) {
      const local = new Y.XmlElement('image');
      paragraph.push([local]);
      local.setAttribute('src', id);
    }
    const external = new Y.XmlElement('image');
    paragraph.push([external]);
    const externalURL = 'https://external.fixture/api/private/rest/storage/document/' + source;
    external.setAttribute('src', externalURL);
    const files = indexFiles([
      { id: source, bucket: 'other', blob: 'fixture-blob' },
      ...shared.map(id => ({ id, bucket: 'memo', blob: 'fixture-blob' })),
    ]);
    const result = rewriteMemo(Y.encodeStateAsUpdateV2(doc), files);
    assert.deepEqual(sources(result.assets), [
      { source_id: source, file_id: source },
      ...shared.map(id => ({ source_id: id, file_id: id })),
    ]);
    const copied = '55555555-5555-4555-8555-555555555555';
    Y.applyUpdateV2(saved, publish(result, { [source]: copied }));
    const [replaced, first, second, externalSaved] = saved.getXmlFragment('default').querySelectorAll('image');
    assert.deepEqual([first, second].map(image => image.getAttribute('src')), shared);
    assert.equal(replaced.getAttribute('src'), copied);
    assert.equal(externalSaved.getAttribute('src'), externalURL);
    assert.equal(replaced.getAttribute('alt'), 'fixture caption');
    assert.equal(saved.getXmlFragment('default').get(0).get(0).toString(), 'fixture memo ' + source);
  } finally {
    saved.destroy();
    doc.destroy();
  }
});


test('an external origin cannot name a local file by matching its storage path', () => {
  const id = '11111111-1111-4111-8111-111111111111';
  const legacy = '/api/private/rest/storage/document/' + id;
  const origins = ['https://legacy.fixture'];
  assert.equal(documentId(id, origins), id);
  assert.equal(documentId(legacy, origins), id);
  assert.equal(documentId(origins[0] + legacy, origins), id);
  for (const origin of ['https://external.fixture', 'https://legacy.fixture.external', 'http://legacy.fixture', '//external.fixture']) {
    assert.equal(documentId(origin + legacy, origins), null);
  }
});

test('scopes owner substitutions and missing-file fallback to the admitted whiteboard locators', () => {
  const original = '11111111-1111-4111-8111-111111111111';
  const missing = '22222222-2222-4222-8222-222222222222';
  const copied = '33333333-3333-4333-8333-333333333333';
  const external = 'https://external.fixture/api/private/rest/storage/document/' + original;
  const locators = { local: original, external, missing: '/api/private/rest/storage/document/' + missing };
  const elements = Object.keys(locators).map((fileId, i) => (
    { id: 'element-' + i, type: 'image', fileId, index: 'a' + i, isDeleted: false }
  ));
  const files = indexFiles([original, missing].map(id => ({ id, blob: id })));
  const staged = rewriteSnapshot(encodeSnapshot({ elements, assets: locators, appState: {} }), files);
  const prepared = decodeSnapshot(staged.snapshot).assets;
  assert.notEqual(prepared.local, original);
  assert.notEqual(prepared.missing, missing);
  assert.equal(prepared.external, external);
  assert.deepEqual({ ...decodeSnapshot(publish(staged, { [original]: copied })).assets },
    { local: copied, external, missing });
});

test('removes a whiteboard locator whose file has no bytes or no row and keeps its element and the present image', () => {
  const kept = '11111111-1111-4111-8111-111111111111';
  const lost = '22222222-2222-4222-8222-222222222222';
  const unknown = '33333333-3333-4333-8333-333333333333';
  const external = 'https://external.fixture/picture.png';
  const locators = { kept, lost: '/api/files/' + lost, unknown, external };
  const elements = Object.keys(locators).map((fileId, i) => (
    { id: 'element-' + fileId, type: 'image', fileId, index: 'a' + i, isDeleted: false }
  ));
  elements.push({ id: 'arrow', type: 'arrow', index: 'a9', isDeleted: false, endBinding: { elementId: 'element-lost' } });
  const original = encodeSnapshot({ elements, assets: locators, appState: {} });
  const files = indexFiles([{ id: kept, blob: 'kept-blob' }, { id: lost, blob: 'lost-blob' }]);
  const result = rewriteSnapshot(original, files, [], new Set(['lost-blob']));
  assert.deepEqual(result.counters, { live: 4, locatorless: 1, missingFile: 1, absentBytes: 1 });
  assert.deepEqual(sources(result.assets), [{ source_id: kept, file_id: kept }]);
  const saved = decodeSnapshot(publish(result));
  assert.deepEqual({ ...saved.assets }, { kept, external });
  assert.deepEqual(saved.elements.map(e => e.id), elements.map(e => e.id), 'every element stays, the arrow bound to it too');
});

test('replaces a memo image whose file has no bytes by its alt text and keeps the present image', () => {
  const kept = '11111111-1111-4111-8111-111111111111';
  const lost = '22222222-2222-4222-8222-222222222222';
  const doc = new Y.Doc();
  const saved = new Y.Doc();
  try {
    const paragraph = new Y.XmlElement('paragraph');
    doc.getXmlFragment('default').push([paragraph]);
    const text = new Y.XmlText();
    const present = new Y.XmlElement('image');
    const missing = new Y.XmlElement('image');
    const silent = new Y.XmlElement('image');
    paragraph.push([text, present, missing, silent]);
    text.insert(0, 'before ');
    present.setAttribute('src', '/api/files/' + kept);
    missing.setAttribute('src', '/api/files/' + lost);
    missing.setAttribute('alt', 'lost caption');
    silent.setAttribute('src', lost);
    const files = indexFiles([{ id: kept, blob: 'kept-blob' }, { id: lost, blob: 'lost-blob' }]);
    const result = rewriteMemo(Y.encodeStateAsUpdateV2(doc), files, [], new Set(['lost-blob']));
    assert.deepEqual(result.counters, { live: 3, locatorless: 0, missingFile: 0, absentBytes: 2 });
    assert.deepEqual(sources(result.assets), [{ source_id: kept, file_id: kept }]);
    Y.applyUpdateV2(saved, publish(result));
    const images = saved.getXmlFragment('default').querySelectorAll('image');
    assert.deepEqual(images.map(image => image.getAttribute('src')), ['/api/files/' + kept]);
    assert.equal(saved.getXmlFragment('default').get(0).toString(),
      '<paragraph>before <image src="/api/files/' + kept + '"></image>lost caption</paragraph>');
  } finally {
    saved.destroy();
    doc.destroy();
  }
});

test('an absent body is counted, but a present body that cannot be read fails the preparation', async () => {
  const fs = require('node:fs/promises');
  const os = require('node:os');
  const path = require('node:path');
  const root = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'rehome-tree-')));
  const outside = await fs.mkdtemp(path.join(os.tmpdir(), 'rehome-outside-'));
  try {
    await fs.writeFile(path.join(root, 'present'), 'body');
    await fs.mkdir(path.join(root, 'unreadable'));
    await fs.writeFile(path.join(outside, 'secret'), 'outside');
    await fs.symlink(path.join(outside, 'secret'), path.join(root, 'escape'));
    assert.deepEqual(await readSnapshot(root, 'present'), Buffer.from('body'));
    assert.equal(await readSnapshot(root, 'absent'), null);
    await assert.rejects(readSnapshot(root, 'unreadable'), { code: 'EISDIR' });
    await assert.rejects(readSnapshot(root, 'escape'), /outside the file tree/);
  } finally {
    await fs.rm(root, { recursive: true });
    await fs.rm(outside, { recursive: true });
  }
});
