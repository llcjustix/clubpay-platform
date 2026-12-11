import 'package:flutter/material.dart';
import 'package:flutter/cupertino.dart';
import '../../../core/club_theme.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:go_router/go_router.dart';
import '../../../core/providers.dart';
import '../../../core/ui.dart';
import '../domain/qr_models.dart';
import '../../payment/domain/payment_state.dart';

class ComputerScreen extends ConsumerStatefulWidget {
  const ComputerScreen({super.key, required this.token, this.reservationId});
  final String token;
  final String? reservationId;
  @override
  ConsumerState<ComputerScreen> createState() => _ComputerScreenState();
}

class _ComputerScreenState extends ConsumerState<ComputerScreen> {
  late Future<QrComputer> _future;
  final _amount = TextEditingController();
  String? _tariff, _provider;
  bool _busy = false;
  @override
  void initState() {
    super.initState();
    _load();
  }

  void _load() {
    _future = ref.read(qrRepositoryProvider).resolve(widget.token);
    // The returned balance can be created by an Agent event while this screen
    // is open. Always request the current profile balance with the PC details.
    ref.invalidate(balancesProvider);
  }

  @override
  void dispose() {
    _amount.dispose();
    super.dispose();
  }

  Future<void> _submit(QrComputer pc, bool redeem) async {
    if (pc.previewOnly) return;
    final amount = _amount.text.isEmpty ? null : int.tryParse(_amount.text);
    if (!redeem &&
        _amount.text.isNotEmpty &&
        (amount == null || amount <= 0 || amount > 100000000)) {
      showFailure(context, const FormatException('operation_failed'));
      return;
    }
    setState(() => _busy = true);
    ref
        .read(analyticsProvider)
        .track(
          redeem ? 'paid_time_used' : 'checkout_started',
          screen: 'computer',
        );
    final repo = ref.read(paymentRepositoryProvider);
    final provider =
        _provider ?? pc.providers.where((p) => p.available).firstOrNull?.id;
    final tariff = _tariff ?? pc.tariffs.firstOrNull?.id;
    final intent = PendingOperation.request(
      token: pc.token,
      tariff: tariff,
      amount: amount,
      provider: provider,
      redeem: redeem,
      isExtension: pc.type == 'session_extend',
    );
    try {
      final operation = await repo.begin(
        token: pc.token,
        tariff: tariff,
        amount: amount,
        provider: provider,
        redeem: redeem,
        testPayment: !redeem && provider == 'mock',
        isExtension: pc.type == 'session_extend',
        pcId: pc.pcId.isEmpty ? null : pc.pcId,
        pcLabel: pc.label,
        clubId: pc.clubId,
      );
      if (mounted) context.push('/session', extra: operation);
      ref.read(analyticsProvider).track('checkout_created', screen: 'computer');
    } catch (e) {
      // Once submission was persisted, only recovery/status is offered.
      final pending = await repo.pending();
      if (mounted) {
        ref
            .read(analyticsProvider)
            .track('checkout_failed', screen: 'computer');
        if (pending != null && pending.matchesRequest(intent)) {
          context.push('/session', extra: pending);
        } else {
          showFailure(context, e);
        }
      }
    } finally {
      if (mounted) setState(() => _busy = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final l = context.l;
    return FutureBuilder(
      future: _future,
      builder: (context, snapshot) {
        if (!snapshot.hasData) {
          return AppPage(
            title: l.pc,
            children: [
              if (snapshot.hasError) ...[
                Text(errorLabel(context, snapshot.error!)),
                ActionButton(
                  label: l.refresh,
                  onPressed: () => setState(_load),
                ),
              ] else
                const PageSkeleton(rows: 3),
            ],
          );
        }
        final pc = snapshot.data!;
        final available = pc.providers.where((p) => p.available).toList();
        final selectedProvider = _provider ?? available.firstOrNull?.id;
        final selectedTariff = _tariff ?? pc.tariffs.firstOrNull?.id;
        final balances = ref.watch(balancesProvider);
        final club = balances.asData?.value
            .where((b) => b.clubId == pc.clubId)
            .firstOrNull;
        final seconds = club?.secondsForZone(pc.zone) ?? 0;
        final balanceUsable = club != null && club.online && !club.stale;
        String providerName(String id) => switch (id) {
          'click' => l.click,
          'payme' => l.payme,
          _ => l.mock,
        };
        final extension = pc.type == 'session_extend';
        final status = pc.status == 'not_connected'
            ? l.pcNotConnected
            : (pc.status == 'offline' || pc.status == 'unknown')
            ? l.noConnection
            : widget.reservationId != null
            ? l.ownReservation
            : extension
            ? l.ownActiveSession
            : switch (pc.status) {
                'available' => l.available,
                'sleeping' => l.sleeping,
                'occupied' || 'frozen' => l.occupied,
                _ => l.maintenance,
              };
        return AppPage(
          title: pc.clubName,
          leading: Padding(
            padding: const EdgeInsets.all(5),
            child: IconButton.filledTonal(
              tooltip: l.home,
              style: IconButton.styleFrom(backgroundColor: ClubColors.surface),
              onPressed: () =>
                  context.canPop() ? context.pop() : context.go('/home'),
              icon: const Icon(CupertinoIcons.chevron_back, size: 23),
            ),
          ),
          children: [
            const Center(
              child: Icon(
                CupertinoIcons.desktopcomputer,
                size: 64,
                color: ClubColors.muted,
              ),
            ),
            const SizedBox(height: 16),
            Text(
              pc.label,
              textAlign: TextAlign.center,
              style: Theme.of(context).textTheme.headlineMedium,
            ),
            const SizedBox(height: 6),
            Text(
              pc.zone,
              textAlign: TextAlign.center,
              style: const TextStyle(color: ClubColors.muted),
            ),
            const SizedBox(height: 28),
            SettingsGroup(
              children: [
                SettingsRow(
                  icon: CupertinoIcons.desktopcomputer,
                  color: widget.reservationId != null
                      ? ClubColors.orange
                      : pc.status == 'available'
                      ? ClubColors.green
                      : ClubColors.orange,
                  title: status,
                ),
                if (pc.previewOnly)
                  SettingsRow(
                    icon: CupertinoIcons.info,
                    color: const Color(0xff8e8e93),
                    title: l.liveCatalogPreview,
                    onTap: () => showCupertinoDialog<void>(
                      context: context,
                      builder: (dialogContext) => CupertinoAlertDialog(
                        title: Text(l.liveCatalogPreview),
                        content: Text(l.liveCatalogPreviewHelp),
                        actions: [
                          CupertinoDialogAction(
                            onPressed: () => Navigator.pop(dialogContext),
                            child: Text(l.gotIt),
                          ),
                        ],
                      ),
                    ),
                  ),
              ],
            ),
            if (!pc.previewOnly) ...[
              const SizedBox(height: 20),
              if (widget.reservationId == null && !extension)
                ActionButton(
                  label: l.reservePc,
                  icon: CupertinoIcons.calendar_badge_plus,
                  onPressed: _busy || pc.pcId.isEmpty
                      ? null
                      : () {
                          ref
                              .read(analyticsProvider)
                              .track('reservation_opened', screen: 'computer');
                          context.push(
                            '/reservation/${pc.pcId}?club=${Uri.encodeComponent(pc.clubName)}&zone=${Uri.encodeComponent(pc.zone)}&pc=${Uri.encodeComponent(pc.label)}',
                          );
                        },
                ),
              if (widget.reservationId == null && !extension)
                const SizedBox(height: 8),
              // A running session can only be extended by a new payment.
              // Do not offer balance redemption here: it is a start-session
              // action and would be misleading after the PC is already live.
              if (!extension) ...[
                const SizedBox(height: 28),
                InfoCard(
                  accent: true,
                  children: [
                    Text(
                      l.balanceInZone(pc.zone),
                      style: Theme.of(context).textTheme.titleMedium,
                    ),
                    gap,
                    balances.when(
                      data: (_) => Text(
                        seconds <= 0
                            ? l.zeroMinutes
                            : timeLabel(context, seconds),
                        style: Theme.of(context).textTheme.headlineSmall,
                      ),
                      loading: () => Text(l.balancePending),
                      error: (e, _) => Text(errorLabel(context, e)),
                    ),
                    if (club?.stale == true || club?.online == false) ...[
                      const SizedBox(height: 8),
                      Text(
                        club?.stale == true ? l.balanceStale : l.clubOffline,
                        style: const TextStyle(
                          color: ClubColors.muted,
                          fontSize: 13,
                        ),
                      ),
                    ],
                    const SizedBox(height: 8),
                    Text(
                      l.zoneConversionHelp,
                      style: const TextStyle(
                        color: ClubColors.muted,
                        fontSize: 13,
                      ),
                    ),
                    if (seconds > 0)
                      ActionButton(
                        label: l.useBalance,
                        icon: Icons.play_arrow,
                        busy: _busy,
                        onPressed: pc.canStart && balanceUsable && !_busy
                            ? () => _submit(pc, true)
                            : null,
                      ),
                  ],
                ),
              ],
            ],
            const SizedBox(height: 8),
            SectionCaption(
              pc.previewOnly
                  ? l.gameTime
                  : extension
                  ? l.extendFor
                  : l.packages,
            ),
            SettingsGroup(
              inset: 16,
              children: [
                for (final t in pc.tariffs)
                  SettingsRow(
                    title: tariffLabel(context, t.seconds),
                    trailing: Text(l.price(t.price)),
                    selected:
                        !pc.previewOnly &&
                        selectedTariff == t.id &&
                        _amount.text.isEmpty,
                    onTap: _busy || pc.previewOnly
                        ? null
                        : () => setState(() {
                            _tariff = t.id;
                            _amount.clear();
                          }),
                  ),
              ],
            ),
            if (pc.hourlyPrice > 0 && !pc.previewOnly) ...[
              gap,
              TextField(
                controller: _amount,
                keyboardType: TextInputType.number,
                inputFormatters: [
                  FilteringTextInputFormatter.digitsOnly,
                  LengthLimitingTextInputFormatter(9),
                ],
                decoration: InputDecoration(labelText: l.customAmount),
                onChanged: (_) => setState(() {}),
              ),
              gap,
              Text(extension ? l.extensionCustomHelp : l.customHelp),
            ],
            if (!pc.previewOnly) ...[
              const SizedBox(height: 28),
              SectionCaption(l.providers),
              gap,
              if (available.isEmpty)
                Text(l.noProviders)
              else
                SettingsGroup(
                  inset: 16,
                  children: [
                    for (final p in available)
                      SettingsRow(
                        title: providerName(p.id),
                        selected: selectedProvider == p.id,
                        onTap: _busy
                            ? null
                            : () => setState(() => _provider = p.id),
                      ),
                  ],
                ),
              ActionButton(
                label: extension
                    ? (selectedProvider == 'mock'
                          ? l.testPayAndExtend
                          : l.payAndExtend)
                    : (selectedProvider == 'mock' ? l.testPayAndStart : l.pay),
                icon: selectedProvider == 'mock'
                    ? Icons.play_arrow
                    : Icons.open_in_new,
                busy: _busy,
                onPressed:
                    pc.canStart &&
                        selectedProvider != null &&
                        (selectedTariff != null || _amount.text.isNotEmpty)
                    ? () => _submit(pc, false)
                    : null,
              ),
            ],
          ],
        );
      },
    );
  }
}
