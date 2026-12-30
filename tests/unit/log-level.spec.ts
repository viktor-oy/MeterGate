import { logLevels } from '../../src/controlplane/config/log-level';

describe('logLevels', () => {
  it('defaults to info', () => {
    expect(logLevels(undefined)).toEqual(['log', 'warn', 'error', 'fatal']);
    expect(logLevels('')).toEqual(['log', 'warn', 'error', 'fatal']);
  });

  it('enables the named level and everything above it, any case', () => {
    expect(logLevels('DEBUG')).toEqual(['debug', 'log', 'warn', 'error', 'fatal']);
    expect(logLevels('warn')).toEqual(['warn', 'error', 'fatal']);
    expect(logLevels('Error')).toEqual(['error', 'fatal']);
  });

  it.each(['verbose', 'warning', 'log', 'trace', 'constructor'])('rejects %s', (value) => {
    expect(() => logLevels(value)).toThrow('LOG_LEVEL must be debug, info, warn or error');
  });
});
