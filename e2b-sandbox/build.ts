import 'dotenv/config';
import { Template, defaultBuildLogger } from 'e2b';
import { scandrixStaticVmTemplate, scandrixTestVmTemplate } from './template';

async function main() {
    const staticVm = await Template.build(scandrixStaticVmTemplate, 'scandrix-static-vm', {
        cpuCount: 2,
        memoryMB: 1536,
        onBuildLogs: defaultBuildLogger(),
    });

    const testVm = await Template.build(scandrixTestVmTemplate, 'scandrix-test-vm', {
        cpuCount: 4,
        memoryMB: 4096,
        onBuildLogs: defaultBuildLogger(),
    });

    console.log('\nScanDrix hardened E2B Pro templates ready:');
    console.log(`E2B_TEMPLATE_STATIC_ID=${staticVm.templateId}`);
    console.log(`E2B_TEMPLATE_TEST_ID=${testVm.templateId}`);
    console.log(`E2B_TEMPLATE_ID=${staticVm.templateId}`);
    console.log('\nFor e2b-fallback, re-run with E2B_API_KEY set to the secondary Pro account key and store as E2B_FALLBACK_TEMPLATE_*');
}

main().catch((err) => {
    console.error(err);
    process.exit(1);
});
