<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Revue de Code IA &amp; Porte de Sécurité Open-Source</h1>
</div>

<div align="center">
  <a href="https://makeapullrequest.com">
    <img alt="PRs Welcome" src="https://img.shields.io/badge/PRs-welcome-darkgreen.svg?style=shields" />
  </a>
  <a href="https://github.com/Santosh-Prasad-Verma/ScanDrix" target="_blank">
    <img src="https://img.shields.io/github/stars/Santosh-Prasad-Verma/ScanDrix" alt="GitHub Stars" />
  </a>
  <a href="./LICENSE">
    <img src="https://img.shields.io/badge/license-AGPLv3-red" alt="License: AGPL-3.0" />
  </a>
</div>

<br />

<div align="center">
  <a href="./README.md">English</a> ·
  <a href="./README.hi.md">हिन्दी</a> ·
  <a href="./README.es.md">Español</a> ·
  <a href="./README.zh-CN.md">简体中文</a> ·
  <a href="./README.ja.md">日本語</a> ·
  <strong>Français</strong> ·
  <a href="./README.de.md">Deutsch</a> ·
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>Revue de code IA et porte de sécurité SAST rapide et open-source pour chaque pull request. Votre code, votre LLM, vos règles.</strong></div>

<br />

<div align="center">
  ScanDrix analyse les pull requests sur GitHub, GitLab, Bitbucket, Azure DevOps et Forgejo.
  Auto-hébergez-le avec Docker, Kubernetes ou votre propre LLM (Ollama / vLLM / BYOK), ou utilisez ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Site web</a> ·
  <a href="https://discord.gg/scandrix">Communauté</a> ·
  <a href="https://docs.scandrix.dev">Documentation</a> ·
  <strong><a href="https://app.scandrix.dev">Essayer ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guide d'auto-hébergement</a></strong>
</div>

## Démarrage rapide auto-hébergé en 60 secondes

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Pourquoi les équipes choisissent ScanDrix

- **Indépendant du modèle** : Utilisez Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama ou tout endpoint compatible OpenAI.
- **Zéro marge sur les coûts LLM** : Utilisez directement vos propres identifiants fournisseur (BYOK) ou des ScanDrix Credits prépayés au coût fournisseur. Aucun multiplicateur caché.
- **Apprend de votre contexte** : Drixy s'adapte à l'architecture de votre dépôt, au graphe de symboles AST, à vos standards et à votre workflow.
- **Vous fixez les règles** : Définissez des règles de revue Drixy personnalisées en langage naturel ou dans `.scandrix.yml`, et appliquez-les par organisation, dépôt ou chemin de fichier.
- **Confidentialité et sécurité** : Le code source n'est jamais utilisé pour entraîner des modèles de fondation, l'isolation des locataires est assurée par PostgreSQL Row-Level Security (`FORCE RLS`), les secrets sont chiffrés avec AES-256-GCM (`KMS`), et les runners auto-hébergés ou isolés (air-gapped) sont pris en charge. Les instances auto-hébergées envoient un signal de vie anonyme par jour UTC contenant uniquement des compteurs agrégés — sans code, nom ni identifiant. Désactivez-le avec `SCANDRIX_TELEMETRY_DISABLED=true`. Voir [Gestion des données](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Workflow Git natif** : Fonctionne directement dans les PRs sur GitHub, GitLab, Bitbucket, Azure DevOps et Forgejo.
- **Prêt pour CI/CD et MCP** : Intégrez des portes de politique AST + LLM, les règles Drixy et les outils Model Context Protocol (MCP) dans vos workflows d'équipe.
- **Impact opérationnel** : Suivez les métriques de livraison Cockpit, les synthèses DORA, l'efficacité des Drixy Rules et les anomalies non résolues dans les pull requests.

## Points forts de la revue de code IA auto-hébergée, BYOK et MCP

<details>
  <summary><strong>🔑 Apportez votre propre clé (Bring Your Own Key)</strong></summary>
<br />
Connectez vos propres identifiants fournisseur et choisissez les modèles utilisés par ScanDrix : OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral, ou des endpoints auto-hébergés vLLM et Ollama. Les identifiants sont chiffrés avec AES-256-GCM et la facturation reste directement sur votre compte fournisseur, sans marge LLM.

<br />
<br />

En savoir plus dans le [Guide BYOK](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Utilisation des tokens</strong></summary>
<br />
Suivez la consommation de tokens lors des revues de code IA, identifiez les postes de coût par dépôt, configurez des garde-fous budgétaires et des limites de rafale, et gardez une utilisation des modèles prévisible à mesure que l'adoption progresse.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules permet aux équipes de définir des consignes de revue et de sécurité en langage naturel (depuis le tableau de bord ou <code>.scandrix.yml</code> / <code>.drixy/rules</code>) et de les appliquer aux organisations, dépôts, motifs de chemin ou sources de règles globales. Drixy utilise ces règles comme contexte lors des revues de pull requests et permet de prévisualiser leur impact avec des Dry Runs sur des PRs historiques avant mise en application.

<br />
<br />

En savoir plus dans le [Guide Drixy Rules](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit aide les équipes à suivre la couverture des revues ScanDrix, les métriques d'ingénierie DORA, le temps de cycle des PRs, la préparation de la file de fusion, les taux de déclenchement des Drixy Rules et la santé du pipeline de livraison à l'échelle de l'organisation.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Suivez automatiquement les suggestions non implémentées issues de pull requests fermées par statut, sévérité, catégorie et dépôt, et laissez Drixy les marquer automatiquement comme résolues lorsqu'un correctif arrive dans une future PR.

</details>

## Démarrer

Choisissez le workflow adapté à votre façon d'utiliser ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ Essayer ScanDrix Cloud</h3>
      Commencez à relire vos pull requests en quelques minutes sans gérer d'infrastructure, avec BYOK ou ScanDrix Credits et les métriques de livraison Cockpit.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Créer un compte gratuit</a> ·
      <a href="https://www.scandrix.dev/pricing">Voir les tarifs</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 Auto-héberger ScanDrix</h3>
      Déployez sur Docker Compose, Kubernetes ou AWS ECS Terraform avec GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo et Ollama/vLLM.
      <br />
      <sub>Prérequis : ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis et RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guide d'installation</a> ·
      <a href="https://www.scandrix.dev/book">Planifier une démo</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Explorer la documentation</h3>
      Connectez vos dépôts, configurez BYOK ou des modèles locaux, rédigez des Drixy Rules personnalisées et consultez les analyses sécurité et DORA.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Démarrage rapide</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Contribuer localement</h3>
      Exécutez localement l'API backend Go, le worker, la passerelle de webhooks et les services associés :
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Guide de contribution</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Docs démarrage rapide</a>
    </td>
  </tr>
</table>

## Structure du dépôt

ScanDrix s'articule autour d'un monorepo Go modulaire (`github.com/scandrix/backend`), accompagné des dépôts frontend (`ScanDrix-Dashboard`) et site web/documentation (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Serveur API REST HTTP Chi
│   ├── server/           # Binaire combiné du plan de contrôle (entrypoint Docker)
│   ├── worker/           # Consommateur du pipeline de revue, planificateur cron et relais outbox
│   ├── webhooks/         # Vérificateur de signatures et ingestion des webhooks Git
│   └── mcp-manager/      # Catalogue de connexions MCP et gestionnaire OAuth
├── internal/
│   ├── review/           # Pipeline de revue de PR en 16 étapes et harnais de vérification
│   ├── agentharness/     # Boucle d'agent multi-critique indépendante du fournisseur
│   ├── llm/              # Passerelle LLM multi-fournisseurs et couche BYOK chiffrée
│   ├── platform/         # Adaptateurs SCM (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Règles déterministes, analyseurs AST et moteur de règles Drixy
│   └── database/         # Dépôts pgx/v5 avec isolation des locataires PostgreSQL RLS
├── migrations/           # Migrations SQL (001–101) et scripts de rôles à moindre privilège
├── skills/               # Compétences d'agent éditeur IA intégrées (SKILL.md)
├── evals/                # Harnais d'évaluation déterministe hors ligne
├── monitoring/           # Tableaux de bord Grafana, alertes SLO et guides Axiom APL
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose et configs conteneurs
```

| Chemin | Rôle |
| --- | --- |
| `cmd/api` & `cmd/server` | API Go principale pour l'authentification, les organisations, Drixy Rules, la facturation, SSO/SCIM, les intégrations et l'orchestration des revues. |
| `cmd/worker` | Consommateur en arrière-plan pour l'exécution des revues de PR, les synthèses DORA, la résolution des suggestions, le relais outbox et la balise de télémétrie. |
| `cmd/webhooks` | Passerelle d'ingestion des webhooks vérifiant les signatures et mettant en file les événements de GitHub, GitLab, Bitbucket, Azure DevOps et Forgejo. |
| `internal/review` & `internal/agentharness` | Pipeline de revue de PR multi-étapes, score de complexité AST, pare-feu de sécurité et boucle de vérification adversariale. |
| `internal/llm` | Passerelle LLM intégrée et couche BYOK chiffrée prenant en charge 20+ fournisseurs hébergés et locaux. |

Pour les instructions complètes d'installation, suivez [`CONTRIBUTING.md`](./CONTRIBUTING.md) ou la [documentation de démarrage rapide](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Fonctionnalité | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Tarif | Gratuit | $10/dev par mois ou $8/dev par an (₹850/dev par mois ou ₹680/dev par an) + crédits prépayés en option | Sur mesure |
| Licence | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Hébergement | Auto-hébergé **ou** ScanDrix Cloud | ScanDrix Cloud (essai gratuit de 14 jours) | VPC auto-hébergé / air-gapped **ou** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| Utilisation PR | PRs illimitées avec votre propre clé API | PRs illimitées avec BYOK ou ScanDrix Credits | PRs illimitées (BYOK, LLM interne ou géré par ScanDrix) |
| Membres de l'espace de travail | Illimité | Illimité (siège facturé uniquement pour les auteurs actifs de revues IA) | Illimité |
| Drixy Rules | Jusqu'à 10 règles actives | Illimitées + Sources de règles globales | Illimitées + Sources de règles globales |
| Plugins connectés | Jusqu'à 3 | Illimités | Illimités |
| Drixy Issues & Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, portes pré-fusion et commits de correction vérifiés | ❌ | ✅ | ✅ |
| Métriques d'ingénierie / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & approvisionnement SCIM | ❌ | ❌ | ✅ |
| RBAC granulaire, journaux d'audit & synchronisation data warehouse | ❌ | ❌ | ✅ |
| Déploiement & support | Support communautaire Discord | Communauté Discord + support e-mail · File prioritaire & IP de sortie fixe | Air-gapped / VPC privé + accompagnement dédié & SLA 99.9% |

[Comparer toutes les offres →](https://www.scandrix.dev/pricing)

## Ressources

| Ressource | Description |
| --- | --- |
| [Site web](https://www.scandrix.dev) | En savoir plus sur ScanDrix, ses fonctionnalités et ses tarifs. |
| [Documentation](https://docs.scandrix.dev) | Guides d'installation, documentation produit et instructions d'auto-hébergement. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Commencez à analyser vos pull requests sans gérer d'infrastructure. |
| [Guide d'auto-hébergement](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Déployez ScanDrix sur Docker Compose, Kubernetes ou des VPCs air-gapped. |
| [Communauté Discord](https://discord.gg/scandrix) | Posez vos questions, obtenez de l'aide et échangez avec l'équipe ScanDrix. |
| [Tarifs](https://www.scandrix.dev/pricing) | Comparez les éditions Community, Teams et Enterprise. |
| [Planifier une démo](https://www.scandrix.dev/book) | Échangez avec l'équipe ScanDrix sur l'installation, l'auto-hébergement ou vos besoins entreprise. |

## Licence

ScanDrix est un logiciel open-source sous licence unique publié sous la **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Contribuer

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

Nous accueillons les contributions de toute taille sous **AGPL-3.0** !

Corrigez une faute de frappe, améliorez la documentation, signalez un bug, proposez une fonctionnalité ou ouvrez une pull request pour quelque chose qui devrait exister. Consultez [`CONTRIBUTING.md`](./CONTRIBUTING.md) pour démarrer localement.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Sécurité</a> ·
  <a href="https://www.scandrix.dev/terms">Conditions</a> ·
  <a href="https://www.scandrix.dev/privacy">Confidentialité</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Sous-traitants</a>
</div>
