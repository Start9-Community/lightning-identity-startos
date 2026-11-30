import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.1.2:0',
  releaseNotes: {
    en_US:
      "The Credentials health check now says whether sending is off, on, or authorized but not working. In the Admin UI, an identity's payments and invoices show their payment hash: click one to select all of it.",
    es_ES:
      'La comprobación de estado «Credenciales» indica ahora si los envíos están desactivados, activados o autorizados pero sin funcionar. En la interfaz de administración, los pagos y las facturas de una identidad muestran su hash de pago: haga clic en uno para seleccionarlo entero.',
    de_DE:
      'Die Zustandsprüfung „Zugangsdaten“ zeigt jetzt an, ob das Senden deaktiviert, aktiviert oder autorisiert, aber nicht funktionsfähig ist. In der Admin-Oberfläche zeigen die Zahlungen und Rechnungen einer Identität ihren Zahlungs-Hash: Ein Klick darauf markiert ihn vollständig.',
    pl_PL:
      'Kontrola stanu „Poświadczenia” informuje teraz, czy wysyłanie jest wyłączone, włączone, czy autoryzowane, lecz niedziałające. W panelu administracyjnym płatności i faktury tożsamości pokazują swój hash płatności: kliknięcie zaznacza go w całości.',
    fr_FR:
      "Le contrôle d'état « Identifiants » indique désormais si les envois sont désactivés, activés ou autorisés mais non fonctionnels. Dans l'interface d'administration, les paiements et les factures d'une identité affichent leur hash de paiement : un clic le sélectionne en entier.",
  },
  // Nothing on disk differs from 0.1.1:0 (the health check is the package's
  // own code and the payment hashes were always stored), so there is nothing
  // to do in either direction. The way back stops there: v0.1.1_0.ts keeps
  // `down` impossible.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
