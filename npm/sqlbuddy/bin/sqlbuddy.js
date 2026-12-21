#!/usr/bin/env node
'use strict';
const { spawnSync } = require('node:child_process');
const path = require('node:path');

const packages = {
  'darwin-arm64': '@yyx462/sqlbuddy-darwin-arm64',
  'darwin-x64': '@yyx462/sqlbuddy-darwin-x64',
  'linux-x64': '@yyx462/sqlbuddy-linux-x64',
  'linux-arm64': '@yyx462/sqlbuddy-linux-arm64',
  'win32-x64': '@yyx462/sqlbuddy-windows-x64',
  'win32-arm64': '@yyx462/sqlbuddy-windows-arm64',
};

const platform = `${process.platform}-${process.arch}`;
const pkg = packages[platform];
let binary;

if (pkg) {
  try {
    const dir = path.dirname(require.resolve(`${pkg}/package.json`));
    binary = path.join(dir, 'bin', process.platform === 'win32' ? 'sql-buddy.exe' : 'sql-buddy');
  } catch {
    binary = undefined;
  }
}

if (!binary) {
  const reason = pkg
    ? `the ${pkg} package did not install`
    : `there is no build yet for ${platform}`;
  process.stderr.end(
    `sql-buddy: ${reason}.\n` +
      'Install it again with:  npm install -g @yyx462/sqlbuddy\n' +
      'Or build it yourself (needs Go):  go install github.com/yyx462/sql-buddy/go/cmd/sql-buddy@latest\n',
  );
  process.exit(1);
}

const result = spawnSync(binary, process.argv.slice(2), { stdio: 'inherit' });
if (result.error) {
  console.error('sql-buddy: could not start:', result.error.message);
  process.exit(1);
}
process.exit(result.status === null ? 1 : result.status);
