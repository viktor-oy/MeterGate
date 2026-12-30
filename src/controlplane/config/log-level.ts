import type { LogLevel } from '@nestjs/common';

// Same LOG_LEVEL values as the Data Plane; each enables its Nest level and everything above it.
const levels = new Map<string, LogLevel[]>([
  ['debug', ['debug', 'log', 'warn', 'error', 'fatal']],
  ['info', ['log', 'warn', 'error', 'fatal']],
  ['warn', ['warn', 'error', 'fatal']],
  ['error', ['error', 'fatal']]
]);

export function logLevels(value: string | undefined): LogLevel[] {
  const name = (value ?? '').toLowerCase() || 'info';
  const enabled = levels.get(name);
  if (!enabled) {
    throw new Error(`LOG_LEVEL must be debug, info, warn or error, got "${value ?? ''}"`);
  }
  return enabled;
}
