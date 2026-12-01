import { IMPOSSIBLE, VersionInfo } from '@start9labs/start-sdk'

export const v_0_1_1_0 = VersionInfo.of({
  version: '0.1.1:0',
  releaseNotes: {
    en_US:
      'Several public domains. Every domain on the Public interface is now served, and each identity lives on one of them, so the same name on two domains is two identities. Each domain can have its own static site, and Upload Site and Remove Site ask which one. The Set Primary Domain action is gone: you choose the domain when you add an identity. Your existing identities and site stay on the domain they were on.',
    es_ES:
      'Varios dominios públicos. Ahora se sirve cada dominio de la interfaz «Público» y cada identidad vive en uno de ellos, de modo que el mismo nombre en dos dominios son dos identidades. Cada dominio puede tener su propio sitio estático, y Subir sitio y Eliminar sitio preguntan cuál. La acción Establecer dominio principal desaparece: el dominio se elige al añadir una identidad. Sus identidades y su sitio actuales permanecen en el dominio en el que estaban.',
    de_DE:
      'Mehrere öffentliche Domains. Jede Domain der Schnittstelle „Öffentlich“ wird jetzt bedient, und jede Identität liegt auf genau einer davon; derselbe Name auf zwei Domains sind also zwei Identitäten. Jede Domain kann ihre eigene statische Website haben, und „Website hochladen“ und „Website entfernen“ fragen, für welche. Die Aktion „Primäre Domain festlegen“ entfällt: Die Domain wird beim Anlegen einer Identität gewählt. Ihre bestehenden Identitäten und Ihre Website bleiben auf der Domain, auf der sie waren.',
    pl_PL:
      'Wiele domen publicznych. Obsługiwana jest teraz każda domena interfejsu „Publiczny”, a każda tożsamość działa w jednej z nich, więc ta sama nazwa w dwóch domenach to dwie tożsamości. Każda domena może mieć własną statyczną witrynę, a akcje „Prześlij witrynę” i „Usuń witrynę” pytają, której dotyczą. Akcja „Ustaw domenę główną” została usunięta: domenę wybiera się przy dodawaniu tożsamości. Dotychczasowe tożsamości i witryna pozostają w domenie, w której były.',
    fr_FR:
      "Plusieurs domaines publics. Chaque domaine de l'interface « Public » est désormais servi, et chaque identité vit sur l'un d'eux : le même nom sur deux domaines correspond donc à deux identités. Chaque domaine peut avoir son propre site statique, et « Téléverser le site » et « Supprimer le site » demandent lequel. L'action « Définir le domaine principal » disparaît : le domaine se choisit à l'ajout d'une identité. Vos identités et votre site existants restent sur le domaine où ils se trouvaient.",
  },
  // Nothing to do on the way up: identities and a site from 0.1.0 are put
  // on the domain they were on when the service starts (docs/design.md
  // § 16.6), which also covers a restore of an older backup. There is no way
  // back: 0.1.0 keys identities by name alone and reads a single site/.
  migrations: {
    up: async () => {},
    down: IMPOSSIBLE,
  },
})
