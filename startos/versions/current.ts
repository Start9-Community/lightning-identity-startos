import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.1.5:0',
  releaseNotes: {
    en_US: `Fixes three security issues that were reported privately. Updating is recommended if you use Nostr Wallet Connect.

After updating, check each identity's connections in the Admin UI and revoke again any that you had revoked but that shows as active.

- Security: a connected app could make another identity's unpaid invoice show as paid.
- Security: a connection that was revoked, or ended by rotating the wallet key, could become active again.
- Security: AMP payments could have escaped the 24-hour sending cap and are now refused; the service never sends them.
- Fix: apps are told the amount received when a payer sends more than an invoice asks.`,
    es_ES: `Corrige tres problemas de seguridad comunicados en privado. Se recomienda actualizar si usa Nostr Wallet Connect.

Después de actualizar, revise las conexiones de cada identidad en la interfaz de administración y vuelva a revocar las que hubiera revocado y aparezcan como activas.

- Seguridad: una aplicación conectada podía hacer que una factura impagada de otra identidad apareciera como pagada.
- Seguridad: una conexión revocada, o terminada al rotar la clave del monedero, podía volver a estar activa.
- Seguridad: los pagos AMP podían escapar al límite de envío de 24 horas y ahora se rechazan; el servicio nunca los envía.
- Corrección: las aplicaciones reciben el importe recibido cuando un pagador envía más de lo que pide una factura.`,
    de_DE: `Behebt drei vertraulich gemeldete Sicherheitsprobleme. Ein Update wird empfohlen, wenn Sie Nostr Wallet Connect nutzen.

Prüfen Sie nach dem Update in der Admin-Oberfläche die Verbindungen jeder Identität und widerrufen Sie erneut jede, die Sie widerrufen hatten und die als aktiv angezeigt wird.

- Sicherheit: Eine verbundene App konnte eine unbezahlte Rechnung einer anderen Identität als bezahlt erscheinen lassen.
- Sicherheit: Eine widerrufene oder durch Rotieren des Wallet-Schlüssels beendete Verbindung konnte wieder aktiv werden.
- Sicherheit: AMP-Zahlungen konnten dem 24-Stunden-Sendelimit entgehen und werden jetzt abgelehnt; der Dienst sendet sie nie.
- Korrektur: Apps wird der erhaltene Betrag gemeldet, wenn ein Zahler mehr sendet, als eine Rechnung verlangt.`,
    pl_PL: `Naprawia trzy poufnie zgłoszone problemy z bezpieczeństwem. Aktualizacja jest zalecana, jeśli używasz Nostr Wallet Connect.

Po aktualizacji sprawdź w panelu administracyjnym połączenia każdej tożsamości i ponownie unieważnij te, które były unieważnione, a są pokazywane jako aktywne.

- Bezpieczeństwo: połączona aplikacja mogła sprawić, że nieopłacona faktura innej tożsamości była pokazywana jako opłacona.
- Bezpieczeństwo: połączenie unieważnione lub zakończone przez rotację klucza portfela mogło znów stać się aktywne.
- Bezpieczeństwo: płatności AMP mogły ominąć dobowy limit wysyłania i są teraz odrzucane; usługa nigdy ich nie wysyła.
- Poprawka: aplikacje otrzymują otrzymaną kwotę, gdy płatnik wyśle więcej, niż wymaga faktura.`,
    fr_FR: `Corrige trois problèmes de sécurité signalés en privé. La mise à jour est recommandée si vous utilisez Nostr Wallet Connect.

Après la mise à jour, vérifiez les connexions de chaque identité dans l'interface d'administration et révoquez à nouveau celles que vous aviez révoquées et qui apparaissent comme actives.

- Sécurité : une application connectée pouvait faire apparaître comme payée une facture impayée d'une autre identité.
- Sécurité : une connexion révoquée, ou terminée par la rotation de la clé du portefeuille, pouvait redevenir active.
- Sécurité : les paiements AMP pouvaient échapper au plafond d'envoi sur 24 heures et sont désormais refusés ; le service n'en envoie jamais.
- Correction : les applications reçoivent le montant reçu lorsqu'un payeur envoie plus que ce que demande une facture.`,
  },
  // Data is compatible back to 0.1.1:0, the multi-domain format.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
