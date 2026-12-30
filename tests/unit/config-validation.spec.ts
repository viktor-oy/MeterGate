import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { dump, load } from 'js-yaml';
import { MeterGateConfigService } from '../../src/controlplane/config/metergate-config.service';

describe('MeterGateConfigService', () => {
  beforeEach(() => {
    process.env.METERGATE_CONFIG_PATH = 'infra/metergate.yml';
    delete process.env.METERGATE_L2_API_KEY_TTL_SECONDS;
  });

  afterAll(() => {
    delete process.env.METERGATE_L2_API_KEY_TTL_SECONDS;
  });

  it('loads a config with protected routes and plans', () => {
    const service = new MeterGateConfigService();

    expect(service.get().protectedRoutes).toHaveLength(2);
    expect(service.getPlanLimit('free', 'graphql')).toEqual({ limit: 6, unit: 'minute' });
  });

  describe('API key L2 TTL', () => {
    it('comes from the file by default', () => {
      expect(new MeterGateConfigService().get().cache.l2.apiKeyTtlSeconds).toBe(30);
    });

    it('is overridden by METERGATE_L2_API_KEY_TTL_SECONDS', () => {
      process.env.METERGATE_L2_API_KEY_TTL_SECONDS = '300';
      expect(new MeterGateConfigService().get().cache.l2.apiKeyTtlSeconds).toBe(300);
    });

    it.each(['10', '5', '0', '-1', '30.5', '30s', 'abc'])('rejects METERGATE_L2_API_KEY_TTL_SECONDS=%s', (value) => {
      process.env.METERGATE_L2_API_KEY_TTL_SECONDS = value;
      expect(() => new MeterGateConfigService()).toThrow('METERGATE_L2_API_KEY_TTL_SECONDS must be above the 10s sync interval');
    });

    it('rejects a file value at or below the sync interval', () => {
      const config = load(readFileSync('infra/metergate.yml', 'utf8')) as { cache: { l2: { apiKeyTtlSeconds: number } } };
      config.cache.l2.apiKeyTtlSeconds = 10;
      const path = join(mkdtempSync(join(tmpdir(), 'metergate-')), 'metergate.yml');
      writeFileSync(path, dump(config));
      process.env.METERGATE_CONFIG_PATH = path;

      expect(() => new MeterGateConfigService()).toThrow('must be above the 10s sync interval');
    });
  });
});
