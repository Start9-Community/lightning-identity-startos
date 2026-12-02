import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.1.3:0',
  releaseNotes: {
    en_US: `First release on the community registry.

- Lightning Addresses and NIP-05 names: any number of name@yourdomain on your LND node, with zap receipts.
- Nostr Wallet Connect, with permissions and a budget for each connection.
- A wallet with its own balance for each identity.
- Sending is off until you authorize it, then capped inside LND.
- One or more public domains, each with its own site.
- A built-in Nostr relay. No credentials in the process that faces the internet.

New since the betas: the Credentials health check says where sending stands, the Admin UI shows payment hashes, and rare timing bugs are fixed.`,
    es_ES: `Primera versión en el registro de la comunidad.

- Lightning Addresses y nombres NIP-05: tantas direcciones nombre@sudominio como quiera en su nodo LND, con recibos de zap.
- Nostr Wallet Connect, con permisos y presupuesto por conexión.
- Un monedero con saldo propio por identidad.
- Los envíos están desactivados hasta que los autorice, y después limitados dentro de LND.
- Uno o varios dominios públicos, cada uno con su sitio.
- Un relay de Nostr integrado. Ninguna credencial en el proceso expuesto a internet.

Novedades desde las betas: la comprobación «Credenciales» indica el estado de los envíos, la interfaz de administración muestra los hashes de pago y se corrigen errores de sincronización poco frecuentes.`,
    de_DE: `Erste Veröffentlichung in der Community-Registry.

- Lightning Addresses und NIP-05-Namen: beliebig viele Adressen name@ihredomain auf Ihrem LND-Node, mit Zap-Belegen.
- Nostr Wallet Connect, mit Berechtigungen und Budget je Verbindung.
- Ein Wallet mit eigenem Guthaben je Identität.
- Senden ist deaktiviert, bis Sie es autorisieren, und danach innerhalb von LND begrenzt.
- Eine oder mehrere öffentliche Domains, jede mit eigener Website.
- Ein integriertes Nostr-Relay. Keine Zugangsdaten im öffentlich erreichbaren Prozess.

Neu seit den Betas: Die Prüfung „Zugangsdaten“ zeigt den Stand des Sendens, die Admin-Oberfläche zeigt Zahlungs-Hashes, und seltene Timing-Fehler sind behoben.`,
    pl_PL: `Pierwsze wydanie w rejestrze społeczności.

- Lightning Addresses i nazwy NIP-05: dowolna liczba adresów nazwa@twojadomena na węźle LND, z potwierdzeniami zapów.
- Nostr Wallet Connect, z uprawnieniami i budżetem dla każdego połączenia.
- Portfel z własnym saldem dla każdej tożsamości.
- Wysyłanie jest wyłączone do czasu autoryzacji, a potem ograniczone wewnątrz LND.
- Jedna lub kilka domen publicznych, każda z własną witryną.
- Wbudowany przekaźnik Nostr. Żadnych poświadczeń w procesie wystawionym do internetu.

Nowości od wersji beta: kontrola „Poświadczenia” pokazuje stan wysyłania, panel administracyjny pokazuje hashe płatności, a rzadkie błędy synchronizacji zostały naprawione.`,
    fr_FR: `Première version dans le registre communautaire.

- Lightning Addresses et noms NIP-05 : autant d'adresses nom@votredomaine que souhaité sur votre nœud LND, avec reçus de zap.
- Nostr Wallet Connect, avec permissions et budget par connexion.
- Un portefeuille avec son propre solde par identité.
- Les envois sont désactivés jusqu'à votre autorisation, puis plafonnés au sein de LND.
- Un ou plusieurs domaines publics, chacun avec son site.
- Un relais Nostr intégré. Aucun identifiant dans le processus exposé à Internet.

Nouveautés depuis les bêtas : le contrôle « Identifiants » indique où en sont les envois, l'interface d'administration affiche les hashes de paiement, et de rares erreurs de synchronisation sont corrigées.`,
  },
  // Nothing on disk differs from 0.1.2:0: the fixes are in the service's
  // code and in the copies of khatru and go-nostr it is built from. So there
  // is nothing to do in either direction, and going back to 0.1.2:0 is
  // allowed; v0.1.1_0.ts still stops the way back there.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
