#!/usr/bin/env python3
"""
Dead Link Checker - CLI + GUI in one file

Usage:
    python3 dead_link_checker.py              # Launch GUI
    python3 dead_link_checker.py [options]    # Run CLI mode

CLI Examples:
    python3 dead_link_checker.py /path/to/markdown
    python3 dead_link_checker.py --web /path/to/markdown
    python3 dead_link_checker.py --file /path/to/markdown
    python3 dead_link_checker.py --interval 5s /path/to/markdown
"""

import sys
import os
import re
import json
import hashlib
import asyncio
import argparse
from pathlib import Path
from datetime import datetime
from typing import Dict, List, Tuple, Optional
from dataclasses import dataclass, asdict
from concurrent.futures import ThreadPoolExecutor

# GUI imports (lazy - only if needed)
def import_gui_deps():
    try:
        import tkinter as tk
        from tkinter import ttk, scrolledtext, messagebox, filedialog
        return tk, ttk, scrolledtext, messagebox, filedialog
    except ImportError:
        return None, None, None, None, None

# Try to import httpx for async HTTP, fall back to requests
try:
    import httpx
    HAS_HTTPX = True
except ImportError:
    HAS_HTTPXX = False
    try:
        import requests
        HAS_REQUESTS = True
    except ImportError:
        HAS_REQUESTS = False

# Try to import rich for better CLI output
try:
    from rich.console import Console
    from rich.table import Table
    from rich.panel import Panel
    from rich.progress import Progress
    HAS_RICH = True
except ImportError:
    HAS_RICH = False


@dataclass
class LinkResult:
    """Result of checking a single link"""
    file: str
    line: int
    url: str
    link_type: str  # 'local', 'web', 'anchor'
    status: str  # 'ok', 'broken', 'error', 'skipped'
    status_code: Optional[int] = None
    error: Optional[str] = None
    notes: str = ""


@dataclass
class CheckConfig:
    """Configuration for link checking"""
    timeout: int = 10
    rate_limit: float = 0.1  # seconds between requests
    user_agent: str = "DeadLinkChecker/1.0"
    ignore_patterns: List[str] = None
    cache_ttl: int = 86400  # 24 hours in seconds
    
    def __post_init__(self):
        if self.ignore_patterns is None:
            self.ignore_patterns = []


class LinkCache:
    """Cache for web link check results"""
    
    def __init__(self, cache_file: str = None):
        if cache_file is None:
            cache_file = os.path.join(os.path.dirname(__file__), ".dead_link_cache.json")
        self.cache_file = cache_file
        self.cache: Dict[str, dict] = {}
        self.load()
    
    def load(self):
        """Load cache from file"""
        if os.path.exists(self.cache_file):
            try:
                with open(self.cache_file, 'r') as f:
                    self.cache = json.load(f)
            except (json.JSONDecodeError, IOError):
                self.cache = {}
    
    def save(self):
        """Save cache to file"""
        try:
            with open(self.cache_file, 'w') as f:
                json.dump(self.cache, f, indent=2)
        except IOError:
            pass
    
    def get(self, url: str) -> Optional[dict]:
        """Get cached result if valid"""
        if url in self.cache:
            entry = self.cache[url]
            # Check if cache is still valid (within TTL)
            if datetime.now().timestamp() - entry.get('timestamp', 0) < 86400:
                return entry
        return None
    
    def set(self, url: str, result: dict):
        """Cache a result"""
        self.cache[url] = {
            **result,
            'timestamp': datetime.now().timestamp()
        }
        self.save()


class MarkdownLinkParser:
    """Parse markdown files and extract links"""
    
    # Markdown link patterns
    LINK_PATTERN = re.compile(r'\[([^\]]*)\]\(([^)]+)\)')
    # Reference links
    REF_PATTERN = re.compile(r'\[([^\]]+)\]\[([^\]]*)\]')
    REF_DEF_PATTERN = re.compile(r'^\[([^\]]+)\]:\s*(.+)$', re.MULTILINE)
    # HTML links
    HTML_LINK_PATTERN = re.compile(r'<a\s+[^>]*href=["\']([^"\']+)["\'][^>]*>')
    # Image links
    IMAGE_PATTERN = re.compile(r'!\[([^\]]*)\]\(([^)]+)\)')
    # Wiki-style links (Obsidian)
    WIKI_LINK_PATTERN = re.compile(r'\[\[([^\]]+)\]\]')
    
    def parse_file(self, file_path: Path) -> List[Tuple[int, str, str]]:
        """
        Parse a markdown file and extract links.
        Returns list of (line_number, link_text, url)
        """
        links = []
        
        try:
            with open(file_path, 'r', encoding='utf-8', errors='ignore') as f:
                lines = f.readlines()
        except IOError as e:
            return []
        
        # Collect reference definitions
        ref_defs = {}
        for line in lines:
            match = self.REF_DEF_PATTERN.match(line.strip())
            if match:
                ref_id = match.group(1).lower()
                ref_defs[ref_id] = match.group(2).split()[0]  # Take URL part
        
        for line_num, line in enumerate(lines, 1):
            # Standard markdown links
            for match in self.LINK_PATTERN.finditer(line):
                text, url = match.groups()
                links.append((line_num, text, url.strip()))
            
            # Image links
            for match in self.IMAGE_PATTERN.finditer(line):
                text, url = match.groups()
                links.append((line_num, f"img:{text}", url.strip()))
            
            # Wiki-style links
            for match in self.WIKI_LINK_PATTERN.finditer(line):
                target = match.group(1)
                links.append((line_num, f"wiki:{target}", target))
            
            # HTML links
            for match in self.HTML_LINK_PATTERN.finditer(line):
                url = match.group(1)
                links.append((line_num, "html_link", url.strip()))
            
            # Reference links
            for match in self.REF_PATTERN.finditer(line):
                text, ref_id = match.groups()
                ref_id = ref_id.lower() if ref_id else text.lower()
                if ref_id in ref_defs:
                    links.append((line_num, text, ref_defs[ref_id]))
        
        return links


class DeadLinkChecker:
    """Main link checker class"""
    
    def __init__(self, config: CheckConfig = None):
        self.config = config or CheckConfig()
        self.cache = LinkCache()
        self.parser = MarkdownLinkParser()
        self.results: List[LinkResult] = []
        self.executor = ThreadPoolExecutor(max_workers=10)
    
    def resolve_local_link(self, file_path: Path, link: str) -> Tuple[bool, str]:
        """
        Resolve a local link relative to the file.
        Returns (exists, resolved_path)
        """
        # Remove anchor part
        link = link.split('#')[0]
        
        # Skip external URLs
        if link.startswith(('http://', 'https://', 'mailto:', 'ftp://')):
            return True, link  # Consider valid, will be checked as web link
        
        # Skip anchor-only links
        if link.startswith('#'):
            return True, link
        
        # Resolve relative path
        if not link.startswith('/'):
            resolved = file_path.parent / link
        else:
            # Absolute path from some root - try relative to current dir
            resolved = Path.cwd() / link.lstrip('/')
        
        # Check if exists
        if resolved.exists():
            return True, str(resolved)
        
        # Try without extension (common in markdown)
        for ext in ['', '.md', '.markdown', '.txt']:
            if not resolved.suffix:
                test_path = Path(str(resolved) + ext)
                if test_path.exists():
                    return True, str(test_path)
        
        return False, str(resolved)
    
    def categorize_link(self, url: str) -> str:
        """Categorize a link as 'local', 'web', or 'anchor'"""
        if url.startswith('#'):
            return 'anchor'
        if url.startswith(('http://', 'https://')):
            return 'web'
        if url.startswith(('mailto:', 'ftp://', 'tel:')):
            return 'special'
        return 'local'
    
    async def check_web_link(self, url: str) -> Tuple[int, str]:
        """Check a web link asynchronously"""
        # Check cache first
        cached = self.cache.get(url)
        if cached:
            return cached.get('status_code', 0), cached.get('error', '')
        
        # Skip ignored patterns
        for pattern in self.config.ignore_patterns:
            if re.search(pattern, url):
                return 0, 'ignored'
        
        if HAS_HTTPX:
            try:
                async with httpx.AsyncClient(
                    timeout=self.config.timeout,
                    follow_redirects=True,
                    headers={'User-Agent': self.config.user_agent}
                ) as client:
                    response = await client.get(url)
                    status = response.status_code
                    error = ''
                    
                    if status >= 400:
                        error = f'HTTP {status}'
                    elif status >= 300:
                        error = f'Redirect to {response.headers.get("location", "")}'
                    
                    # Cache result
                    self.cache.set(url, {'status_code': status, 'error': error})
                    return status, error
                    
            except httpx.TimeoutException:
                return 0, 'timeout'
            except httpx.RequestError as e:
                return 0, str(e)
            except Exception as e:
                return 0, str(e)
        
        elif HAS_REQUESTS:
            # Fallback to synchronous requests
            try:
                import requests
                response = requests.get(
                    url, 
                    timeout=self.config.timeout,
                    headers={'User-Agent': self.config.user_agent},
                    allow_redirects=True
                )
                status = response.status_code
                error = ''
                
                if status >= 400:
                    error = f'HTTP {status}'
                
                self.cache.set(url, {'status_code': status, 'error': error})
                return status, error
                
            except requests.Timeout:
                return 0, 'timeout'
            except requests.RequestException as e:
                return 0, str(e)
            except Exception as e:
                return 0, str(e)
        
        else:
            return 0, 'no_http_library'
    
    def check_local_link(self, file_path: Path, url: str) -> Tuple[bool, str]:
        """Check a local file link"""
        exists, resolved = self.resolve_local_link(file_path, url)
        
        if exists:
            return True, 'ok'
        else:
            return False, f'not_found: {resolved}'
    
    async def check_file(self, file_path: Path, check_web: bool = True, check_local: bool = True) -> List[LinkResult]:
        """Check all links in a single file"""
        results = []
        links = self.parser.parse_file(file_path)
        
        for line_num, text, url in links:
            link_type = self.categorize_link(url)
            
            # Skip if not requested type
            if link_type == 'web' and not check_web:
                continue
            if link_type == 'local' and not check_local:
                continue
            
            result = LinkResult(
                file=str(file_path),
                line=line_num,
                url=url,
                link_type=link_type,
                status='ok'
            )
            
            if link_type == 'web':
                status_code, error = await self.check_web_link(url)
                result.status_code = status_code
                if error and error != 'ok':
                    result.status = 'broken' if status_code >= 400 else 'error'
                    result.error = error
                if error == 'ignored':
                    result.status = 'skipped'
                    result.notes = 'Ignored by pattern'
                    
            elif link_type == 'local':
                exists, error = self.check_local_link(file_path, url)
                if not exists:
                    result.status = 'broken'
                    result.error = error
                    
            elif link_type == 'anchor':
                result.status = 'ok'
                result.notes = 'Anchor link (not verified)'
                
            elif link_type == 'special':
                result.status = 'ok'
                result.notes = f'Special link type: {link_type}'
            
            results.append(result)
        
        return results
    
    async def check_directory(self, path: Path, check_web: bool = True, 
                             check_local: bool = True, progress_callback=None) -> List[LinkResult]:
        """Check all markdown files in a directory"""
        all_results = []
        md_files = list(path.rglob('*.md')) + list(path.rglob('*.markdown'))
        
        total = len(md_files)
        
        for file_path in md_files:
            results = await self.check_file(file_path, check_web, check_local)
            all_results.extend(results)
            
            if progress_callback:
                progress_callback(total, file_path)
            
            # Rate limiting for web requests
            if check_web and self.config.rate_limit > 0:
                await asyncio.sleep(self.config.rate_limit)
        
        self.results = all_results
        return all_results
    
    def get_broken_links(self) -> List[LinkResult]:
        """Get only broken links"""
        return [r for r in self.results if r.status == 'broken']
    
    def get_summary(self) -> dict:
        """Get summary statistics"""
        total = len(self.results)
        by_type = {}
        by_status = {}
        
        for r in self.results:
            by_type[r.link_type] = by_type.get(r.link_type, 0) + 1
            by_status[r.status] = by_status.get(r.status, 0) + 1
        
        return {
            'total_links': total,
            'by_type': by_type,
            'by_status': by_status,
            'broken_count': by_status.get('broken', 0)
        }


def format_table_cli(results: List[LinkResult]) -> str:
    """Format results as a table for CLI output"""
    if not HAS_RICH:
        # Simple text table
        lines = []
        lines.append(f"{'File':<40} {'Line':<6} {'Type':<8} {'Status':<10} {'URL'}")
        lines.append("-" * 100)
        for r in results:
            lines.append(f"{r.file:<40} {r.line:<6} {r.link_type:<8} {r.status:<10} {r.url}")
        return '\n'.join(lines)
    
    console = Console()
    table = Table(title="Dead Link Checker Results")
    table.add_column("File", style="cyan", no_wrap=True, max_width=40)
    table.add_column("Line", style="white")
    table.add_column("Type", style="magenta")
    table.add_column("Status", style="green")
    table.add_column("URL", style="yellow")
    
    for r in results:
        status_style = "green" if r.status == 'ok' else "red" if r.status == 'broken' else "yellow"
        table.add_row(
            r.file,
            str(r.line),
            r.link_type,
            f"[{status_style}]{r.status}[/{status_style}]",
            r.url
        )
    
    from io import StringIO
    output = StringIO()
    console.file = output
    console.print(table)
    return output.getvalue()


def run_cli(args):
    """Run CLI mode"""
    path = Path(args.path).resolve()
    
    if not path.exists():
        print(f"Error: Path does not exist: {path}")
        sys.exit(1)
    
    config = CheckConfig(
        timeout=args.timeout,
        rate_limit=args.rate_limit,
        ignore_patterns=args.ignore
    )
    
    checker = DeadLinkChecker(config)
    
    print(f"Scanning: {path}")
    print(f"Mode: web={args.web}, local={args.check_local}")
    print()
    
    async def run_check():
        if args.interval:
            # Watch mode
            interval = args.interval
            if isinstance(interval, str) and interval.endswith('s'):
                interval = int(interval[:-1])
            else:
                interval = int(interval)
            
            while True:
                os.system('clear' if os.name != 'nt' else 'cls')
                print(f"Dead Link Checker - Watch Mode (refresh: {interval}s)")
                print("=" * 60)
                await checker.check_directory(path, args.web, args.check_local)
                print_results(checker)
                print(f"\nNext refresh in {interval} seconds... (Ctrl+C to stop)")
                await asyncio.sleep(interval)
        else:
            await checker.check_directory(path, args.web, args.check_local)
            print_results(checker)
    
    asyncio.run(run_check())


def print_results(checker: DeadLinkChecker):
    """Print results in CLI format"""
    summary = checker.get_summary()
    
    print("\n" + "=" * 60)
    print("SUMMARY")
    print("=" * 60)
    print(f"Total links: {summary['total_links']}")
    print(f"By type: {summary['by_type']}")
    print(f"By status: {summary['by_status']}")
    
    broken = checker.get_broken_links()
    if broken:
        print(f"\n⚠️  BROKEN LINKS ({len(broken)}):")
        print("-" * 60)
        print(format_table_cli(broken))
    else:
        print("\n✅ No broken links found!")


def run_gui():
    """Run GUI mode"""
    tk, ttk, scrolledtext, messagebox, filedialog = import_gui_deps()
    
    if tk is None:
        print("Error: tkinter not available. Install with: pip install tk")
        sys.exit(1)
    
    class DeadLinkCheckerGUI:
        def __init__(self, root):
            self.root = root
            self.root.title("Dead Link Checker")
            self.root.geometry("900x600")
            
            self.checker = None
            self.is_running = False
            
            self.setup_ui()
        
        def setup_ui(self):
            # Main frame
            main_frame = ttk.Frame(self.root, padding="10")
            main_frame.grid(row=0, column=0, sticky="nsew")
            
            self.root.columnconfigure(0, weight=1)
            self.root.rowconfigure(0, weight=1)
            main_frame.columnconfigure(0, weight=1)
            main_frame.rowconfigure(3, weight=1)
            
            # Path selection
            path_frame = ttk.LabelFrame(main_frame, text="Directory", padding="5")
            path_frame.grid(row=0, column=0, sticky="ew", pady=(0, 10))
            path_frame.columnconfigure(1, weight=1)
            
            self.path_var = tk.StringVar()
            ttk.Entry(path_frame, textvariable=self.path_var, width=50).grid(row=0, column=0, sticky="ew", padx=(0, 5))
            ttk.Button(path_frame, text="Browse...", command=self.browse_path).grid(row=0, column=1)
            
            # Options
            options_frame = ttk.LabelFrame(main_frame, text="Options", padding="5")
            options_frame.grid(row=1, column=0, sticky="ew", pady=(0, 10))
            
            self.check_web = tk.BooleanVar(value=True)
            self.check_local = tk.BooleanVar(value=True)
            self.watch_mode = tk.BooleanVar(value=False)
            
            ttk.Checkbutton(options_frame, text="Check Web URLs", variable=self.check_web).grid(row=0, column=0, padx=10)
            ttk.Checkbutton(options_frame, text="Check Local Links", variable=self.check_local).grid(row=0, column=1, padx=10)
            ttk.Checkbutton(options_frame, text="Watch Mode", variable=self.watch_mode).grid(row=0, column=2, padx=10)
            
            # Control buttons
            button_frame = ttk.Frame(main_frame)
            button_frame.grid(row=2, column=0, pady=(0, 10))
            
            self.start_btn = ttk.Button(button_frame, text="Start", command=self.start_check)
            self.start_btn.grid(row=0, column=0, padx=5)
            
            self.stop_btn = ttk.Button(button_frame, text="Stop", command=self.stop_check, state="disabled")
            self.stop_btn.grid(row=0, column=1, padx=5)
            
            ttk.Button(button_frame, text="Clear", command=self.clear_results).grid(row=0, column=2, padx=5)
            
            ttk.Button(button_frame, text="Export", command=self.export_results).grid(row=0, column=3, padx=5)
            
            # Progress
            self.progress_var = tk.DoubleVar()
            self.progress = ttk.Progressbar(main_frame, variable=self.progress_var, maximum=100)
            self.progress.grid(row=3, column=0, sticky="ew", pady=(0, 10))
            
            self.status_var = tk.StringVar(value="Ready")
            ttk.Label(main_frame, textvariable=self.status_var).grid(row=4, column=0, sticky="w")
            
            # Results
            results_frame = ttk.LabelFrame(main_frame, text="Results", padding="5")
            results_frame.grid(row=5, column=0, sticky="nsew")
            results_frame.columnconfigure(0, weight=1)
            results_frame.rowconfigure(0, weight=1)
            
            self.results_text = scrolledtext.ScrolledText(results_frame, wrap=tk.WORD, height=20)
            self.results_text.grid(row=0, column=0, sticky="nsew")
            
            # Configure tags for coloring
            self.results_text.tag_configure("ok", foreground="green")
            self.results_text.tag_configure("broken", foreground="red")
            self.results_text.tag_configure("error", foreground="orange")
            self.results_text.tag_configure("summary", foreground="blue", font=("TkDefaultFont", 10, "bold"))
        
        def browse_path(self):
            path = filedialog.askdirectory()
            if path:
                self.path_var.set(path)
        
        def start_check(self):
            path = self.path_var.get()
            if not path:
                messagebox.showwarning("No Path", "Please select a directory to scan")
                return
            
            if not os.path.isdir(path):
                messagebox.showerror("Invalid Path", "The specified path is not a directory")
                return
            
            self.is_running = True
            self.start_btn.config(state="disabled")
            self.stop_btn.config(state="normal")
            
            # Run check in background thread
            import threading
            thread = threading.Thread(target=self.run_check, args=(path,), daemon=True)
            thread.start()
        
        def stop_check(self):
            self.is_running = False
            self.status_var.set("Stopped by user")
        
        def run_check(self, path):
            """Run the check in a background thread"""
            try:
                config = CheckConfig(timeout=10, rate_limit=0.1)
                self.checker = DeadLinkChecker(config)
                
                async def check():
                    total_files = len(list(Path(path).rglob('*.md')))
                    count = [0]  # Use list to allow modification in nested scope
                    
                    async def progress_cb(total, current_file):
                        count[0] += 1
                        self.root.after(0, lambda: self.update_progress(count[0], total, current_file))
                    
                    await self.checker.check_directory(
                        Path(path), 
                        self.check_web.get(), 
                        self.check_local.get(),
                        progress_cb
                    )
                    self.root.after(0, self.display_results)
                
                asyncio.run(check())
                
            except Exception as e:
                self.root.after(0, lambda: messagebox.showerror("Error", str(e)))
            finally:
                self.root.after(0, self.check_complete)
        
        def update_progress(self, checked, total, current_file):
            percent = (checked / total * 100) if total > 0 else 0
            self.progress_var.set(percent)
            self.status_var.set(f"Checking: {current_file.name} ({checked}/{total})")
        
        def display_results(self):
            """Display results in the text widget"""
            self.results_text.delete(1.0, tk.END)
            
            if not self.checker:
                return
            
            summary = self.checker.get_summary()
            broken = self.checker.get_broken_links()
            
            # Summary
            self.results_text.insert(tk.END, "SUMMARY\n", "summary")
            self.results_text.insert(tk.END, "=" * 60 + "\n")
            self.results_text.insert(tk.END, f"Total links: {summary['total_links']}\n")
            self.results_text.insert(tk.END, f"By type: {summary['by_type']}\n")
            self.results_text.insert(tk.END, f"By status: {summary['by_status']}\n\n")
            
            # Broken links
            if broken:
                self.results_text.insert(tk.END, f"BROKEN LINKS ({len(broken)}):\n", "broken")
                self.results_text.insert(tk.END, "-" * 60 + "\n")
                self.results_text.insert(tk.END, f"{'File':<40} {'Line':<6} {'Type':<8} {'Status':<10} {'URL'}\n")
                self.results_text.insert(tk.END, "-" * 100 + "\n")
                
                for r in broken:
                    self.results_text.insert(tk.END, f"{r.file:<40} {r.line:<6} {r.link_type:<8} {r.status:<10} {r.url}\n", "broken")
            else:
                self.results_text.insert(tk.END, "✅ No broken links found!\n", "ok")
        
        def check_complete(self):
            self.is_running = False
            self.start_btn.config(state="normal")
            self.stop_btn.config(state="disabled")
            self.status_var.set("Ready")
        
        def clear_results(self):
            self.results_text.delete(1.0, tk.END)
            self.progress_var.set(0)
            self.status_var.set("Ready")
        
        def export_results(self):
            if not self.checker:
                messagebox.showinfo("No Results", "No results to export")
                return
            
            file_path = filedialog.asksaveasfilename(
                defaultextension=".md",
                filetypes=[("Markdown", "*.md"), ("JSON", "*.json"), ("Text", "*.txt")]
            )
            
            if file_path:
                try:
                    if file_path.endswith('.json'):
                        with open(file_path, 'w') as f:
                            json.dump([asdict(r) for r in self.checker.results], f, indent=2)
                    else:
                        with open(file_path, 'w') as f:
                            f.write("# Dead Link Checker Results\n\n")
                            summary = self.checker.get_summary()
                            f.write(f"Total links: {summary['total_links']}\n")
                            f.write(f"Broken links: {len(self.checker.get_broken_links())}\n\n")
                            
                            for r in self.checker.get_broken_links():
                                f.write(f"- **{r.file}:{r.line}**: `{r.url}` ({r.error})\n")
                    
                    messagebox.showinfo("Export Complete", f"Results saved to {file_path}")
                except Exception as e:
                    messagebox.showerror("Export Error", str(e))
    
    root = tk.Tk()
    app = DeadLinkCheckerGUI(root)
    root.mainloop()


def main():
    """Main entry point - CLI if args, GUI if no args"""
    if len(sys.argv) > 1:
        # CLI mode
        parser = argparse.ArgumentParser(
            description="Dead Link Checker - Find broken links in markdown files",
            formatter_class=argparse.RawDescriptionHelpFormatter,
            epilog="""
Examples:
  %(prog)s /path/to/markdown           Check all links
  %(prog)s --web /path/to/markdown     Check only web URLs
  %(prog)s --file /path/to/markdown    Check only local file links
  %(prog)s --interval 5s /path         Watch mode, refresh every 5 seconds
            """
        )
        
        parser.add_argument("path", help="Path to directory or file to check")
        parser.add_argument("--web", action="store_true", default=True, help="Check web URLs (default: True)")
        parser.add_argument("--no-web", action="store_true", help="Skip web URL checking")
        parser.add_argument("--file", "--local", action="store_true", default=True, dest="check_local", help="Check local file links (default: True)")
        parser.add_argument("--no-file", "--no-local", action="store_true", dest="no_local", help="Skip local file link checking")
        parser.add_argument("--timeout", type=int, default=10, help="HTTP timeout in seconds (default: 10)")
        parser.add_argument("--rate-limit", type=float, default=0.1, help="Rate limit between requests in seconds (default: 0.1)")
        parser.add_argument("--ignore", action="append", default=[], help="Regex patterns to ignore (can be specified multiple times)")
        parser.add_argument("--interval", type=str, help="Watch mode: refresh interval (e.g., '5s' for 5 seconds)")
        
        args = parser.parse_args()
        
        # Handle negation flags
        if args.no_web:
            args.web = False
        if args.no_local:
            args.check_local = False
        
        run_cli(args)
    else:
        # GUI mode (no arguments)
        run_gui()


if __name__ == "__main__":
    main()
