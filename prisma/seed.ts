import { createHash } from 'node:crypto';
import { PrismaClient } from '@prisma/client';
import * as fs from 'node:fs';
import * as path from 'node:path';

const prisma = new PrismaClient();

const secret = process.env.METERGATE_KEY_HASH_SECRET ?? 'local-demo-secret-change-me';

function hashApiKey(apiKey: string): string {
  return createHash('sha256').update(`${secret}:${apiKey}`).digest('hex');
}

interface SeedTenant {
  id: string;
  slug: string;
  name: string;
  planCode: string;
}

interface SeedApiKey {
  id: string;
  name: string;
  plaintext: string;
}

interface SeedFile {
  tenant: SeedTenant;
  apiKey: SeedApiKey;
  bench?: { tenant: SeedTenant; apiKey: SeedApiKey };
}

async function seedTenantWithKey(seedTenant: SeedTenant, seedKey: SeedApiKey): Promise<void> {
  const tenant = await prisma.tenant.upsert({
    where: { slug: seedTenant.slug },
    update: { planCode: seedTenant.planCode },
    create: {
      id: seedTenant.id,
      slug: seedTenant.slug,
      name: seedTenant.name,
      planCode: seedTenant.planCode
    }
  });

  const keyHash = hashApiKey(seedKey.plaintext);
  await prisma.apiKey.upsert({
    where: { keyHash },
    update: { revokedAt: null, tenantId: tenant.id, keyPrefix: seedKey.plaintext.slice(0, 8) },
    create: {
      id: seedKey.id,
      tenantId: tenant.id,
      name: seedKey.name,
      keyPrefix: seedKey.plaintext.slice(0, 8),
      keyHash
    }
  });
}

async function main(): Promise<void> {
  // Ensure seeding is only executed in development/debug environments
  if (process.env.NODE_ENV === 'production') {
    console.log('Skipping database seed: Not in DEBUG/Development environment.');
    return;
  }

  const seedDataPath = path.resolve(__dirname, '../seed.json');
  const seedData = JSON.parse(fs.readFileSync(seedDataPath, 'utf8')) as SeedFile;

  // Demo key (free plan) and the load-test key (bench plan, effectively unlimited).
  await seedTenantWithKey(seedData.tenant, seedData.apiKey);
  if (seedData.bench) {
    await seedTenantWithKey(seedData.bench.tenant, seedData.bench.apiKey);
  }

  console.log('Database seeding complete using seed.json.');
}

main()
  .then(async () => {
    await prisma.$disconnect();
  })
  .catch(async (error: unknown) => {
    console.error(error);
    await prisma.$disconnect();
    process.exit(1);
  });

