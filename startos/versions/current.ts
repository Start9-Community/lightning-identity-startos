import { VersionInfo } from '@start9labs/start-sdk'

export const current = VersionInfo.of({
  version: '0.1.5:0',
  releaseNotes: {
    en_US: `Fixes security issues reported privately by dritzps. Updating is recommended if you use Nostr Wallet Connect.

After updating, check each identity's connections in the Admin UI and revoke again any that you had revoked but that shows as active.

- Security: a connected app could make another identity's unpaid invoice show as paid.
- Security: a connection that was revoked, or ended by rotating the wallet key, could become active again.
- Security: the 24-hour sending cap could be escaped with AMP payments (now refused) or when LND restarted.
- Fix: a slow payment that fails within 15 minutes no longer counts against the 24-hour cap.
- Fix: apps are told the amount received when a payer overpays an invoice.`,
    es_ES: `Corrige problemas de seguridad comunicados en privado por dritzps. Se recomienda actualizar si usa Nostr Wallet Connect.

Después de actualizar, revise las conexiones de cada identidad en la interfaz de administración y vuelva a revocar las que hubiera revocado y aparezcan como activas.

- Seguridad: una aplicación conectada podía hacer que una factura impagada de otra identidad apareciera como pagada.
- Seguridad: una conexión revocada, o terminada al rotar la clave del monedero, podía volver a estar activa.
- Seguridad: el límite de envío de 24 horas podía eludirse con pagos AMP (ahora rechazados) o al reiniciarse LND.
- Corrección: un pago lento que falla en menos de 15 minutos ya no cuenta para el límite de 24 horas.
- Corrección: las aplicaciones reciben el importe recibido cuando un pagador paga de más.`,
    de_DE: `Behebt von dritzps vertraulich gemeldete Sicherheitsprobleme. Ein Update wird empfohlen, wenn Sie Nostr Wallet Connect nutzen.

Prüfen Sie nach dem Update in der Admin-Oberfläche die Verbindungen jeder Identität und widerrufen Sie erneut jede, die Sie widerrufen hatten und die als aktiv angezeigt wird.

- Sicherheit: Eine verbundene App konnte eine unbezahlte Rechnung einer anderen Identität als bezahlt erscheinen lassen.
- Sicherheit: Eine widerrufene oder durch Rotieren des Wallet-Schlüssels beendete Verbindung konnte wieder aktiv werden.
- Sicherheit: Das 24-Stunden-Sendelimit ließ sich mit AMP-Zahlungen (jetzt abgelehnt) oder bei einem Neustart von LND umgehen.
- Korrektur: Eine langsame Zahlung, die innerhalb von 15 Minuten fehlschlägt, zählt nicht mehr zum 24-Stunden-Limit.
- Korrektur: Apps wird der erhaltene Betrag gemeldet, wenn ein Zahler zu viel zahlt.`,
    pl_PL: `Naprawia problemy z bezpieczeństwem zgłoszone poufnie przez dritzps. Aktualizacja jest zalecana, jeśli używasz Nostr Wallet Connect.

Po aktualizacji sprawdź w panelu administracyjnym połączenia każdej tożsamości i ponownie unieważnij te, które były unieważnione, a są pokazywane jako aktywne.

- Bezpieczeństwo: połączona aplikacja mogła sprawić, że nieopłacona faktura innej tożsamości była pokazywana jako opłacona.
- Bezpieczeństwo: połączenie unieważnione lub zakończone przez rotację klucza portfela mogło znów stać się aktywne.
- Bezpieczeństwo: dobowy limit wysyłania można było ominąć płatnościami AMP (teraz odrzucanymi) lub przy restarcie LND.
- Poprawka: powolna płatność, która zakończy się niepowodzeniem w ciągu 15 minut, nie wlicza się już do limitu dobowego.
- Poprawka: aplikacje otrzymują otrzymaną kwotę, gdy płatnik zapłaci za dużo.`,
    fr_FR: `Corrige des problèmes de sécurité signalés en privé par dritzps. La mise à jour est recommandée si vous utilisez Nostr Wallet Connect.

Après la mise à jour, vérifiez les connexions de chaque identité dans l'interface d'administration et révoquez à nouveau celles que vous aviez révoquées et qui apparaissent comme actives.

- Sécurité : une application connectée pouvait faire apparaître comme payée une facture impayée d'une autre identité.
- Sécurité : une connexion révoquée, ou terminée par la rotation de la clé du portefeuille, pouvait redevenir active.
- Sécurité : le plafond d'envoi sur 24 heures pouvait être contourné par des paiements AMP (désormais refusés) ou lors d'un redémarrage de LND.
- Correction : un paiement lent qui échoue dans les 15 minutes ne compte plus dans le plafond de 24 heures.
- Correction : les applications reçoivent le montant reçu lorsqu'un payeur paie trop.`,
  },
  // Data is compatible back to 0.1.1:0, the multi-domain format.
  migrations: {
    up: async () => {},
    down: async () => {},
  },
})
