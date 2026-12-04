import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: '.',
  timeout: 90000,
  expect: { timeout: 30000 },
  workers: 1,
  use: {
    baseURL: 'http://127.0.0.1:8461',
    launchOptions: { args: ['--use-angle=swiftshader', '--enable-unsafe-swiftshader'] },
  },
  webServer: { command: 'python3 -m http.server 8461 --bind 127.0.0.1 --directory ../web/dist', url: 'http://127.0.0.1:8461', reuseExistingServer: false },
});
