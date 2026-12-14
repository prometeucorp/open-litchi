#!/usr/bin/env node
/**
 * Static & bundle boundary checker for Open Litchi v2 Web UI (Path 2).
 *
 * Proves:
 *  1. src/shared/** imports NOTHING from hub/, autonomous/, app/, or @novnc/novnc.
 *  2. src/hub/** imports NOTHING from autonomous/, app/, or @novnc/novnc.
 *  3. src/autonomous/** imports NOTHING from app/.
 *  4. src/app/** and src/App.tsx NEVER statically import autonomous/ (only lazy dynamic import()).
 *  5. Zero legacy /api/v1/sessions or /ws/sessions endpoints anywhere in src/.
 *  6. (When --check-dist or dist/index.html exists) autonomous & novnc live strictly
 *     in async chunks and are NOT eagerly loaded or modulepreloaded by dist/index.html.
 */

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const rootDir = path.resolve(__dirname, '..');
const srcDir = path.join(rootDir, 'src');
const distDir = path.join(rootDir, 'dist');

const errors = [];

function walkFiles(dir) {
  const out = [];
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...walkFiles(full));
    } else if (/\.(ts|tsx|js|jsx)$/.test(entry.name)) {
      out.push(full);
    }
  }
  return out;
}

function extractImports(content) {
  const staticImports = [];
  const dynamicImports = [];

  const staticRe = /(?:import|export)\s+(?:type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]/g;
  let m;
  while ((m = staticRe.exec(content)) !== null) {
    staticImports.push(m[1]);
  }

  const dynRe = /import\(\s*['"]([^'"]+)['"]\s*\)/g;
  while ((m = dynRe.exec(content)) !== null) {
    dynamicImports.push(m[1]);
  }

  return { staticImports, dynamicImports };
}

function resolveZone(fromFile, specifier) {
  if (!specifier.startsWith('.')) {
    return { external: specifier };
  }
  const abs = path.resolve(path.dirname(fromFile), specifier);
  const rel = path.relative(srcDir, abs).split(path.sep);
  return { zone: rel[0] || '' };
}

for (const file of walkFiles(srcDir)) {
  const relFile = path.relative(srcDir, file);
  const zone = relFile.split(path.sep)[0];
  const content = fs.readFileSync(file, 'utf8');
  const { staticImports, dynamicImports } = extractImports(content);

  // Check zero legacy v0.1/v0.2 session API paths
  if (/\/api\/v1\/sessions\b|\/ws\/sessions\b/.test(content)) {
    errors.push(`[legacy-api] ${relFile} references deprecated /api/v1/sessions or /ws/sessions`);
  }

  const checkAll = (spec, kind) => {
    const target = resolveZone(file, spec);
    if (zone === 'shared') {
      if (target.external === '@novnc/novnc') {
        errors.push(`[boundary] ${relFile} (${kind}) must not import @novnc/novnc`);
      }
      if (target.zone && ['hub', 'autonomous', 'brain', 'app'].includes(target.zone)) {
        errors.push(`[boundary] shared file ${relFile} (${kind}) imports forbidden zone "${target.zone}" (${spec})`);
      }
    } else if (zone === 'hub') {
      if (target.external === '@novnc/novnc') {
        errors.push(`[boundary] hub file ${relFile} (${kind}) must not import @novnc/novnc`);
      }
      if (target.zone && ['autonomous', 'brain', 'app'].includes(target.zone)) {
        errors.push(`[boundary] hub file ${relFile} (${kind}) imports forbidden zone "${target.zone}" (${spec})`);
      }
    } else if (zone === 'autonomous') {
      if (target.zone && ['brain', 'app'].includes(target.zone)) {
        errors.push(`[boundary] autonomous file ${relFile} (${kind}) imports forbidden zone "${target.zone}" (${spec})`);
      }
    } else if (zone === 'brain') {
      if (target.external === '@novnc/novnc') {
        errors.push(`[boundary] brain file ${relFile} (${kind}) must not import @novnc/novnc`);
      }
      if (target.zone && ['autonomous', 'app'].includes(target.zone)) {
        errors.push(`[boundary] brain file ${relFile} (${kind}) imports forbidden zone "${target.zone}" (${spec})`);
      }
    } else if (zone === 'app' || relFile === 'App.tsx') {
      if (
        kind === 'static' &&
        (target.zone === 'autonomous' || target.zone === 'brain' || target.external === '@novnc/novnc')
      ) {
        errors.push(`[lazy-gate] ${relFile} must NOT statically import autonomous, brain, or @novnc/novnc (${spec}); use dynamic import()`);
      }
    }
  };

  for (const s of staticImports) checkAll(s, 'static');
  for (const d of dynamicImports) checkAll(d, 'dynamic');
}

const checkDist = process.argv.includes('--check-dist');
const indexHtmlPath = path.join(distDir, 'index.html');
if (checkDist || fs.existsSync(indexHtmlPath)) {
  if (!fs.existsSync(indexHtmlPath)) {
    errors.push('[dist] dist/index.html missing — run npm run build first');
  } else {
    const html = fs.readFileSync(indexHtmlPath, 'utf8');
    if (/AutonomousModule|BrainModule|autonomous|novnc|rfb-/i.test(html)) {
      errors.push('[dist] dist/index.html eagerly loads or preloads autonomous/brain/novnc chunk');
    }

    const assetsDir = path.join(distDir, 'assets');
    const assetFiles = fs.existsSync(assetsDir) ? fs.readdirSync(assetsDir) : [];
    const hasAutoChunk = assetFiles.some((f) => /AutonomousModule/i.test(f) && f.endsWith('.js'));
    if (!hasAutoChunk) {
      errors.push(
        `[dist] Expected separate async AutonomousModule*.js chunk in dist/assets (found: ${assetFiles.join(', ')})`,
      );
    }

    const hasBrainChunk = assetFiles.some((f) => /BrainModule/i.test(f) && f.endsWith('.js'));
    if (!hasBrainChunk) {
      errors.push(
        `[dist] Expected separate async BrainModule*.js chunk in dist/assets (found: ${assetFiles.join(', ')})`,
      );
    }

    const hasNoVncChunk = assetFiles.some((f) => /^(?:rfb|novnc)/i.test(f) && f.endsWith('.js'));
    if (!hasNoVncChunk) {
      errors.push(
        `[dist] Expected separate async @novnc/novnc (rfb-*.js) chunk in dist/assets (found: ${assetFiles.join(', ')})`,
      );
    }

    // Verify entry bundle(s) referenced in index.html do not inline ControlTowerView / noVNC
    const scriptMatches = [...html.matchAll(/src="\/assets\/([^"]+\.js)"/g)].map((m) => m[1]);
    for (const entryJs of scriptMatches) {
      const entryContent = fs.readFileSync(path.join(assetsDir, entryJs), 'utf8');
      if (
        entryContent.includes('/ws/v1/runs/') ||
        entryContent.includes('/api/v1/automations') ||
        entryContent.includes('/api/v1/brain/') ||
        entryContent.includes('/ws/v1/brain/')
      ) {
        errors.push(`[dist] Entry chunk ${entryJs} inlined Layer 2/3 autonomous or brain endpoints!`);
      }
      if (entryContent.includes('RFB') && entryContent.includes('TightPNG')) {
        errors.push(`[dist] Entry chunk ${entryJs} inlined @novnc/novnc!`);
      }
    }
  }
}

if (errors.length > 0) {
  console.error('Boundary verification FAILED:\n' + errors.map((e) => `  - ${e}`).join('\n'));
  process.exit(1);
}

console.log('Boundary verification PASSED: 0 Hub->Autonomous leaks, 0 Shared->Hub/Autonomous leaks, 0 static L2 imports, 0 legacy session paths.');
if (fs.existsSync(indexHtmlPath)) {
  console.log('Dist chunk isolation PASSED: AutonomousModule & noVNC are strictly async chunks absent from dist/index.html.');
}
