export type RateUnit = 'second' | 'minute' | 'hour';

export type MeterGateConfig = {
  server: {
    port: number;
    apiKeyHeader: string;
  };
  proxy: {
    upstreamUrl: string;
    upstreamTimeoutMs: number;
  };
  cache: {
    l1: {
      apiKeyTtlSeconds: number;
    };
    l2: {
      apiKeyTtlSeconds: number;
      tenantPlanTtlSeconds: number;
    };
  };
  protectedRoutes: Array<{
    id: string;
    method: string;
    pathPrefix: string;
    planGroup: string;
  }>;
  plans: Record<
    string,
    {
      displayName: string;
      shardCount: number;
      groups: Record<
        string,
        {
          limit: number;
          unit: RateUnit;
        }
      >;
    }
  >;
};

export type PlanLimit = {
  limit: number;
  unit: RateUnit;
};
