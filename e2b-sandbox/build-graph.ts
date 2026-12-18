import 'dotenv/config';
import { Template, defaultBuildLogger } from 'e2b';
import { scandrixStaticVmTemplate } from './template';

async function main() {
    const template = await Template.build(scandrixStaticVmTemplate, 'scandrix-sandbox-graph', {
        cpuCount: 2,
        memoryMB: 2560,
        onBuildLogs: defaultBuildLogger(),
    });

    console.log(`\n✅ ScanDrix Graph template ready!\nID: ${template.templateId}\nAdd to env: E2B_TEMPLATE_GRAPH_ID=${template.templateId}`);
}

main().catch((err) => {
    console.error(err);
    process.exit(1);
});
