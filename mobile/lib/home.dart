import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';

import 'drive.dart';
import 'settings.dart';

/// Where a list is: a folder of a space, or the top of a tab.
class Loc {
  final int space; // -1: the top of the Starred, Shared or Offline tab
  final String path, title;
  const Loc(this.space, this.path, this.title);
}

const _tabStarred = 1, _tabShared = 2;

class HomePage extends StatefulWidget {
  final Map status;
  const HomePage({super.key, required this.status});

  @override
  State<HomePage> createState() => _HomePageState();
}

class _HomePageState extends State<HomePage> {
  int tab = 0;
  final stacks = <List<Loc>>[[], [const Loc(-1, '', 'Starred')], [const Loc(-1, '', 'Shared')]];
  List<Space> spaces = [];
  String sort = 'name', kind = 'all';
  bool asc = true;
  StreamSubscription<String>? sub;

  @override
  void initState() {
    super.initState();
    loadSpaces();
    sub = Drive.events.listen((e) {
      if (e == 'vaults' || e == 'changed') loadSpaces();
      if (e == 'share') pickShareTarget();
      if (e == 'noapp') snack('No app on this phone opens this kind of file.');
      if (e == 'sharefailed') snack('The shared files could not be read.');
    });
    Drive.sharedCount().then((n) {
      if (n > 0) pickShareTarget();
    });
  }

  @override
  void dispose() {
    sub?.cancel();
    super.dispose();
  }

  Future<void> loadSpaces() async {
    final s = await Drive.spaces();
    if (!mounted) return;
    setState(() {
      spaces = s;
      final p = s.where((x) => x.personal).firstOrNull;
      if (stacks[0].isEmpty && p != null) stacks[0].add(Loc(p.id, '', 'My files'));
      // A vault that locked: leave it.
      for (final st in stacks) {
        st.removeWhere((l) => l.space >= 0 && spaceOf(l.space)?.vault == true && spaceOf(l.space)?.unlocked != true);
      }
    });
  }

  Space? spaceOf(int id) => spaces.where((s) => s.id == id).firstOrNull;

  void snack(String m) => ScaffoldMessenger.of(context).showSnackBar(SnackBar(content: Text(m)));

  List<Loc> get stack => stacks[tab];
  Loc? get here => stack.isEmpty ? null : stack.last;

  bool get writable {
    final l = here;
    if (l == null || l.space < 0) return false;
    final s = spaceOf(l.space);
    return s != null && !s.readOnly;
  }

  void push(Loc l) => setState(() => stack.add(l));

  Future<void> openItem(Item i) async {
    if (i.isDir) {
      push(Loc(i.space, i.path, i.name));
      return;
    }
    await busy('Opening ${i.name}…', () => Drive.open(i));
  }

  Future<void> openSpace(Space s) async {
    if (s.vault && !s.unlocked) {
      final ok = await unlockVaultDialog(context, s);
      if (ok != true) return;
      await loadSpaces();
    }
    push(Loc(s.id, '', s.name));
  }

  Future<T?> busy<T>(String what, Future<T> Function() f) async {
    showDialog(
      context: context,
      barrierDismissible: false,
      builder: (_) => PopScope(
        canPop: false,
        child: AlertDialog(content: Row(children: [const CircularProgressIndicator(), const SizedBox(width: 20), Expanded(child: Text(what))])),
      ),
    );
    try {
      return await f();
    } catch (e) {
      if (mounted) snack(e.toString());
      return null;
    } finally {
      if (mounted) Navigator.of(context, rootNavigator: true).pop();
    }
  }

  Future<void> pickShareTarget() async {
    final n = await Drive.sharedCount();
    if (n == 0 || !mounted) return;
    final target = await Navigator.push<Loc>(context, MaterialPageRoute(builder: (_) => FolderPicker(spaces: spaces, count: n)));
    if (target == null) {
      await Drive.cancelShared();
      return;
    }
    try {
      final c = await Drive.uploadShared(target.space, target.path);
      if (mounted) snack('$c file${c == 1 ? '' : 's'} will be uploaded to ${target.title}.');
    } catch (e) {
      if (mounted) snack(e.toString());
    }
  }

  Future<void> add() async {
    final l = here!;
    final what = await showModalBottomSheet<String>(
      context: context,
      builder: (c) => SafeArea(
        child: Wrap(children: [
          ListTile(leading: const Icon(Icons.upload_file), title: const Text('Upload files'), onTap: () => Navigator.pop(c, 'upload')),
          ListTile(leading: const Icon(Icons.create_new_folder_outlined), title: const Text('New folder'), onTap: () => Navigator.pop(c, 'folder')),
          ListTile(leading: const Icon(Icons.photo_camera_outlined), title: const Text('Camera'), onTap: () => Navigator.pop(c, 'camera')),
        ]),
      ),
    );
    try {
      switch (what) {
        case 'upload':
          final n = await Drive.pickUpload(l.space, l.path);
          if (n > 0) snack('Uploading $n file${n == 1 ? '' : 's'}…');
        case 'camera':
          if (await Drive.camera(l.space, l.path) > 0) snack('Uploading the photo…');
        case 'folder':
          if (!mounted) return;
          final name = await askName(context, 'New folder', '', 'Create');
          if (name != null) await busy('Creating $name…', () => Drive.mkdir(l.space, l.path, name));
      }
    } catch (e) {
      snack(e.toString());
    }
  }

  Future<void> actions(Item i) async {
    final ro = spaceOf(i.space)?.readOnly ?? true;
    final what = await showModalBottomSheet<String>(
      context: context,
      builder: (c) => SafeArea(
        child: Wrap(children: [
          ListTile(title: Text(i.name, style: const TextStyle(fontWeight: FontWeight.bold)),
              subtitle: Text(i.isDir ? 'Folder' : '${formatSize(i.size)} · ${formatDate(i.mtime)}')),
          if (!i.isDir) ListTile(leading: const Icon(Icons.open_in_new), title: const Text('Open'), onTap: () => Navigator.pop(c, 'open')),
          ListTile(
              leading: Icon(i.starred ? Icons.star : Icons.star_border),
              title: Text(i.starred ? 'Remove star' : 'Add star'),
              onTap: () => Navigator.pop(c, 'star')),
          ListTile(
              leading: Icon(i.offline ? Icons.offline_pin : Icons.offline_pin_outlined),
              title: Text(i.offline ? 'Remove offline copy' : 'Make available offline'),
              onTap: () => Navigator.pop(c, 'offline')),
          if (!i.isDir) ListTile(leading: const Icon(Icons.share), title: const Text('Send a copy'), onTap: () => Navigator.pop(c, 'send')),
          if (!ro) ListTile(leading: const Icon(Icons.drive_file_rename_outline), title: const Text('Rename'), onTap: () => Navigator.pop(c, 'rename')),
          if (!ro) ListTile(leading: const Icon(Icons.delete_outline), title: const Text('Delete'), onTap: () => Navigator.pop(c, 'delete')),
        ]),
      ),
    );
    if (!mounted) return;
    switch (what) {
      case 'open':
        await openItem(i);
      case 'star':
        await Drive.setStar(i, !i.starred);
      case 'offline':
        await Drive.setOffline(i, !i.offline);
        if (!i.offline) snack('${i.name} will be kept on this phone.');
      case 'send':
        await busy('Preparing ${i.name}…', () => Drive.send(i));
      case 'rename':
        final name = await askName(context, 'Rename', i.name, 'Rename');
        if (name != null && name != i.name) await busy('Renaming…', () => Drive.rename(i, name));
      case 'delete':
        final ok = await showDialog<bool>(
          context: context,
          builder: (c) => AlertDialog(
            title: Text('Delete ${i.name}?'),
            content: const Text('It is deleted on every device. It stays in the trash on the server for a while.'),
            actions: [
              TextButton(onPressed: () => Navigator.pop(c, false), child: const Text('Cancel')),
              FilledButton(onPressed: () => Navigator.pop(c, true), child: const Text('Delete')),
            ],
          ),
        );
        if (ok == true) await busy('Deleting…', () => Drive.delete(i));
    }
  }

  Future<void> chooseSort() async {
    final r = await showModalBottomSheet<(String, bool)>(
      context: context,
      builder: (c) => SafeArea(
        child: Wrap(children: [
          for (final (k, label) in [('name', 'Name'), ('modified', 'Last modified'), ('size', 'Size')])
            ListTile(
              title: Text(label),
              trailing: sort == k ? Icon(asc ? Icons.arrow_upward : Icons.arrow_downward) : null,
              onTap: () => Navigator.pop(c, (k, sort == k ? !asc : k == 'name')),
            ),
        ]),
      ),
    );
    if (r != null) {
      setState(() {
        sort = r.$1;
        asc = r.$2;
      });
    }
  }

  @override
  Widget build(BuildContext context) {
    final l = here;
    final sortLabel = {'name': 'Name', 'modified': 'Last modified', 'size': 'Size'}[sort]!;
    Widget body;
    if (l == null) {
      body = const Center(child: CircularProgressIndicator());
    } else if (tab == _tabShared && l.space < 0) {
      body = SpaceGrid(spaces: spaces.where((s) => !s.personal).toList(), onTap: openSpace);
    } else {
      body = ItemGrid(
        key: ValueKey('$tab/${l.space}/${l.path}/$sort/$asc/$kind'),
        load: (o, n) => l.space < 0 ? Drive.starred(sort, asc, kind, o, n) : Drive.list(l.space, l.path, sort, asc, kind, o, n),
        onTap: openItem,
        onLongPress: actions,
        empty: tab == _tabStarred && l.space < 0 ? 'Starred files and folders show here.' : 'This folder is empty.',
      );
    }
    final showFilters = !(tab == _tabShared && (l?.space ?? -1) < 0);
    return PopScope(
      canPop: stack.length <= 1,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop && stack.length > 1) setState(() => stack.removeLast());
      },
      child: Scaffold(
        appBar: AppBar(
          title: Text(l?.title ?? 'Cloud Drive'),
          bottom: stack.length > 1 ? PreferredSize(preferredSize: const Size.fromHeight(28), child: breadcrumb()) : null,
        ),
        drawer: AppDrawer(status: widget.status, spaces: spaces),
        body: Column(children: [
          if (showFilters)
            SingleChildScrollView(
              scrollDirection: Axis.horizontal,
              padding: const EdgeInsets.symmetric(horizontal: 8),
              child: Row(children: [
                TextButton.icon(onPressed: chooseSort, icon: Icon(asc ? Icons.arrow_upward : Icons.arrow_downward, size: 18), label: Text(sortLabel)),
                for (final (k, label) in [('all', 'All'), ('folder', 'Folders'), ('image', 'Images'), ('video', 'Videos'), ('document', 'Documents'), ('audio', 'Audio')])
                  Padding(
                    padding: const EdgeInsets.only(right: 6),
                    child: ChoiceChip(label: Text(label), selected: kind == k, onSelected: (_) => setState(() => kind = k)),
                  ),
              ]),
            ),
          Expanded(child: RefreshIndicator(onRefresh: () async {
            try {
              await Drive.refresh();
            } catch (e) {
              snack(e.toString());
            }
          }, child: body)),
        ]),
        floatingActionButton: writable ? FloatingActionButton(onPressed: add, tooltip: 'Add', child: const Icon(Icons.add)) : null,
        bottomNavigationBar: NavigationBar(
          selectedIndex: tab,
          onDestinationSelected: (i) => setState(() {
            if (i == tab) stack.removeRange(1, stack.length); // tapping the current tab goes to its top
            tab = i;
          }),
          destinations: const [
            NavigationDestination(icon: Icon(Icons.home_outlined), selectedIcon: Icon(Icons.home), label: 'Home'),
            NavigationDestination(icon: Icon(Icons.star_border), selectedIcon: Icon(Icons.star), label: 'Starred'),
            NavigationDestination(icon: Icon(Icons.folder_shared_outlined), selectedIcon: Icon(Icons.folder_shared), label: 'Shared'),
          ],
        ),
      ),
    );
  }

  Widget breadcrumb() => SizedBox(
        height: 28,
        child: ListView(scrollDirection: Axis.horizontal, padding: const EdgeInsets.symmetric(horizontal: 12), children: [
          for (var i = 0; i < stack.length; i++) ...[
            if (i > 0) const Icon(Icons.chevron_right, size: 18),
            InkWell(
              onTap: () => setState(() => stack.removeRange(i + 1, stack.length)),
              child: Center(child: Text(stack[i].title, style: Theme.of(context).textTheme.bodySmall)),
            ),
          ],
        ]),
      );
}

Future<String?> askName(BuildContext context, String title, String initial, String action) {
  final c = TextEditingController(text: initial);
  final dot = initial.lastIndexOf('.');
  c.selection = TextSelection(baseOffset: 0, extentOffset: dot > 0 ? dot : initial.length);
  return showDialog<String>(
    context: context,
    builder: (ctx) => AlertDialog(
      title: Text(title),
      content: TextField(controller: c, autofocus: true, onSubmitted: (v) => Navigator.pop(ctx, v.trim())),
      actions: [
        TextButton(onPressed: () => Navigator.pop(ctx), child: const Text('Cancel')),
        FilledButton(onPressed: () => Navigator.pop(ctx, c.text.trim()), child: Text(action)),
      ],
    ),
  ).then((v) => (v == null || v.isEmpty || v.contains('/')) ? null : v);
}

Future<bool?> unlockVaultDialog(BuildContext context, Space s) {
  final c = TextEditingController();
  String? error;
  var busy = false;
  return showDialog<bool>(
    context: context,
    builder: (ctx) => StatefulBuilder(builder: (ctx, set) {
      Future<void> go() async {
        set(() {
          busy = true;
          error = null;
        });
        try {
          final viaRecovery = await Drive.unlockVault(s.id, c.text);
          if (!ctx.mounted) return;
          Navigator.pop(ctx, true);
          if (viaRecovery) {
            ScaffoldMessenger.of(context).showSnackBar(const SnackBar(
                content: Text('Unlocked with your recovery key. Change the vault\'s password on your computer.')));
          }
        } catch (e) {
          set(() {
            busy = false;
            error = e.toString();
          });
        }
      }

      return AlertDialog(
        title: Text('Unlock ${s.name}'),
        content: Column(mainAxisSize: MainAxisSize.min, children: [
          TextField(
            controller: c,
            obscureText: true,
            autofocus: true,
            onSubmitted: (_) => go(),
            decoration: const InputDecoration(labelText: 'Vault password or recovery key'),
          ),
          if (busy) const Padding(padding: EdgeInsets.only(top: 16), child: LinearProgressIndicator()),
          if (error != null) Padding(padding: const EdgeInsets.only(top: 12), child: Text(error!, style: TextStyle(color: Theme.of(ctx).colorScheme.error))),
        ]),
        actions: [
          TextButton(onPressed: () => Navigator.pop(ctx, false), child: const Text('Cancel')),
          FilledButton(onPressed: busy ? null : go, child: const Text('Unlock')),
        ],
      );
    }),
  );
}

int columns(BuildContext context) => MediaQuery.of(context).orientation == Orientation.portrait ? 2 : 4;

/// A grid of files and folders that loads more as it is scrolled.
class ItemGrid extends StatefulWidget {
  final Future<List<Item>> Function(int offset, int limit) load;
  final void Function(Item) onTap;
  final void Function(Item)? onLongPress;
  final String empty;
  const ItemGrid({super.key, required this.load, required this.onTap, this.onLongPress, required this.empty});

  @override
  State<ItemGrid> createState() => _ItemGridState();
}

class _ItemGridState extends State<ItemGrid> {
  static const page = 200;
  final items = <Item>[];
  bool more = true, loading = false, first = true;
  StreamSubscription<String>? sub;

  @override
  void initState() {
    super.initState();
    loadMore();
    sub = Drive.events.listen((e) {
      if (e == 'changed') reload();
    });
  }

  @override
  void dispose() {
    sub?.cancel();
    super.dispose();
  }

  Future<void> loadMore() async {
    if (loading || !more) return;
    loading = true;
    try {
      final got = await widget.load(items.length, page);
      if (!mounted) return;
      setState(() {
        items.addAll(got);
        more = got.length == page;
        first = false;
      });
    } finally {
      loading = false;
    }
  }

  /// Reloads what is shown (after a change), keeping the scroll depth.
  Future<void> reload() async {
    if (loading) return;
    loading = true;
    try {
      final n = items.length < page ? page : items.length;
      final got = await widget.load(0, n);
      if (!mounted) return;
      setState(() {
        items
          ..clear()
          ..addAll(got);
        more = got.length == n;
      });
    } finally {
      loading = false;
    }
  }

  @override
  Widget build(BuildContext context) {
    if (first) return const Center(child: CircularProgressIndicator());
    if (items.isEmpty) {
      return ListView(children: [Padding(padding: const EdgeInsets.all(48), child: Center(child: Text(widget.empty)))]);
    }
    return GridView.builder(
      physics: const AlwaysScrollableScrollPhysics(),
      padding: const EdgeInsets.fromLTRB(8, 4, 8, 88),
      gridDelegate: SliverGridDelegateWithFixedCrossAxisCount(crossAxisCount: columns(context), childAspectRatio: 0.9, mainAxisSpacing: 8, crossAxisSpacing: 8),
      itemCount: items.length + (more ? 1 : 0),
      itemBuilder: (context, i) {
        if (i >= items.length - 20) loadMore();
        if (i >= items.length) return const Center(child: CircularProgressIndicator());
        final it = items[i];
        return ItemTile(
          key: ValueKey('${it.space}/${it.path}/${it.mtime}'),
          item: it,
          onTap: () => widget.onTap(it),
          onLongPress: widget.onLongPress == null ? null : () => widget.onLongPress!(it),
        );
      },
    );
  }
}

IconData iconOf(String kind) => switch (kind) {
      'folder' => Icons.folder,
      'image' => Icons.image_outlined,
      'video' => Icons.movie_outlined,
      'audio' => Icons.audiotrack_outlined,
      'document' => Icons.description_outlined,
      _ => Icons.insert_drive_file_outlined,
    };

bool _previewable(Item i) => i.kind == 'image' || i.kind == 'video' || i.name.toLowerCase().endsWith('.pdf');

/// One file or folder: its preview (or icon), name and badges.
class ItemTile extends StatefulWidget {
  final Item item;
  final VoidCallback onTap;
  final VoidCallback? onLongPress;
  const ItemTile({super.key, required this.item, required this.onTap, this.onLongPress});

  @override
  State<ItemTile> createState() => _ItemTileState();
}

class _ItemTileState extends State<ItemTile> {
  String? thumb;

  @override
  void initState() {
    super.initState();
    thumb = widget.item.thumb;
    if (thumb == null && !widget.item.isDir && _previewable(widget.item)) {
      Drive.thumbnail(widget.item).then((t) {
        if (mounted && t != null) setState(() => thumb = t);
      }).catchError((_) {});
    }
  }

  @override
  Widget build(BuildContext context) {
    final i = widget.item;
    final cs = Theme.of(context).colorScheme;
    final px = (MediaQuery.of(context).size.width / columns(context) * MediaQuery.of(context).devicePixelRatio).round();
    return Card(
      clipBehavior: Clip.antiAlias,
      margin: EdgeInsets.zero,
      child: InkWell(
        onTap: widget.onTap,
        onLongPress: widget.onLongPress,
        child: Column(crossAxisAlignment: CrossAxisAlignment.stretch, children: [
          Expanded(
            child: Container(
              color: cs.surfaceContainerHighest,
              child: thumb != null
                  ? Image.file(File(thumb!), fit: BoxFit.cover, cacheWidth: px, errorBuilder: (_, _, _) => Icon(iconOf(i.kind), size: 48, color: cs.primary))
                  : Icon(iconOf(i.kind), size: 56, color: i.isDir ? cs.primary : cs.onSurfaceVariant),
            ),
          ),
          Padding(
            padding: const EdgeInsets.fromLTRB(10, 6, 4, 6),
            child: Row(children: [
              Expanded(child: Text(i.name, maxLines: 2, overflow: TextOverflow.ellipsis, style: Theme.of(context).textTheme.bodyMedium)),
              if (i.offline) Icon(Icons.offline_pin, size: 16, color: cs.primary),
              if (i.starred) const Icon(Icons.star, size: 16, color: Colors.amber),
              if (widget.onLongPress != null)
                SizedBox(width: 32, height: 32, child: IconButton(padding: EdgeInsets.zero, iconSize: 20, onPressed: widget.onLongPress, icon: const Icon(Icons.more_vert))),
            ]),
          ),
        ]),
      ),
    );
  }
}

/// The shared folders and vaults.
class SpaceGrid extends StatelessWidget {
  final List<Space> spaces;
  final void Function(Space) onTap;
  const SpaceGrid({super.key, required this.spaces, required this.onTap});

  @override
  Widget build(BuildContext context) {
    final cs = Theme.of(context).colorScheme;
    if (spaces.isEmpty) {
      return ListView(children: const [Padding(padding: EdgeInsets.all(48), child: Center(child: Text('Folders shared with you, and vaults, show here.')))]);
    }
    return GridView.builder(
      physics: const AlwaysScrollableScrollPhysics(),
      padding: const EdgeInsets.all(8),
      gridDelegate: SliverGridDelegateWithFixedCrossAxisCount(crossAxisCount: columns(context), childAspectRatio: 0.9, mainAxisSpacing: 8, crossAxisSpacing: 8),
      itemCount: spaces.length,
      itemBuilder: (context, i) {
        final s = spaces[i];
        final icon = s.vault ? (s.unlocked ? Icons.lock_open : Icons.lock) : Icons.folder_shared;
        final sub = s.vault ? (s.unlocked ? 'Vault · unlocked' : 'Vault · locked') : (s.role == 'owner' ? 'Shared by you' : s.readOnly ? 'Can view' : 'Can edit');
        return Card(
          clipBehavior: Clip.antiAlias,
          margin: EdgeInsets.zero,
          child: InkWell(
            onTap: () => onTap(s),
            child: Column(crossAxisAlignment: CrossAxisAlignment.stretch, children: [
              Expanded(child: Container(color: cs.surfaceContainerHighest, child: Icon(icon, size: 56, color: cs.primary))),
              ListTile(dense: true, title: Text(s.name, maxLines: 1, overflow: TextOverflow.ellipsis), subtitle: Text(sub)),
            ]),
          ),
        );
      },
    );
  }
}

/// Chooses the folder that files shared from another app are saved in.
class FolderPicker extends StatefulWidget {
  final List<Space> spaces;
  final int count;
  const FolderPicker({super.key, required this.spaces, required this.count});

  @override
  State<FolderPicker> createState() => _FolderPickerState();
}

class _FolderPickerState extends State<FolderPicker> {
  final stack = <Loc>[];

  List<Space> get writable => widget.spaces.where((s) => !s.readOnly && (!s.vault || s.unlocked)).toList()
    ..sort((a, b) => a.personal == b.personal ? a.name.compareTo(b.name) : (a.personal ? -1 : 1));

  @override
  Widget build(BuildContext context) {
    final l = stack.isEmpty ? null : stack.last;
    return PopScope(
      canPop: stack.isEmpty,
      onPopInvokedWithResult: (didPop, _) {
        if (!didPop) setState(() => stack.removeLast());
      },
      child: Scaffold(
        appBar: AppBar(title: Text(l == null ? 'Save ${widget.count} file${widget.count == 1 ? '' : 's'} to…' : l.title)),
        body: l == null
            ? ListView(children: [
                for (final s in writable)
                  ListTile(
                    leading: Icon(s.personal ? Icons.home : s.vault ? Icons.lock_open : Icons.folder_shared),
                    title: Text(s.personal ? 'My files' : s.name),
                    onTap: () => setState(() => stack.add(Loc(s.id, '', s.personal ? 'My files' : s.name))),
                  ),
              ])
            : ItemGrid(
                key: ValueKey('${l.space}/${l.path}'),
                load: (o, n) => Drive.list(l.space, l.path, 'name', true, 'folder', o, n),
                onTap: (i) => setState(() => stack.add(Loc(i.space, i.path, i.name))),
                empty: 'No folders here. Save the files here, or go back.',
              ),
        bottomNavigationBar: l == null
            ? null
            : SafeArea(
                child: Padding(
                  padding: const EdgeInsets.all(12),
                  child: FilledButton.icon(onPressed: () => Navigator.pop(context, l), icon: const Icon(Icons.save_alt), label: Text('Save in ${l.title}')),
                ),
              ),
      ),
    );
  }
}
